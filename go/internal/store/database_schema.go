// Port of mj-store/src/database/schema.rs.

package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	// The pure-Go SQLite driver, registered as "sqlite".
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// --- rusqlite's Connection and Transaction on database/sql ---
//
// Rust's store runs on rusqlite, whose Connection is one SQLite connection:
// pragmas, the busy timeout and the transaction behaviour belong to it, and
// a statement run on it while a transaction is open runs inside that
// transaction. A *sql.DB is a pool, so the Go store wraps one pinned
// *sql.Conn instead. Every function of the Rust store that takes
// `&Connection` and begins a transaction takes *Connection; one that only
// runs statements takes a Queryer, which *Connection, *Transaction and the
// readers openReader returns all satisfy, as Rust's Transaction and Reader
// deref to Connection.

// Connection is one SQLite connection, rusqlite's Connection. Its methods
// have the shape of *sql.DB's, without contexts, and all run on the same
// underlying connection.
type Connection struct {
	db   *sql.DB
	conn *sql.Conn
	// immediate is rusqlite's transaction behaviour for Begin: true for
	// TransactionBehavior::Immediate, false for the Deferred default.
	immediate bool
	// open is the transaction in progress, nil outside one.
	open *Transaction
	// observed is set once the connection's writes report what they change
	// (observeConnection).
	observed *observedConnection
}

// Transaction is rusqlite's Transaction. Dropping a Rust transaction rolls
// it back; Go callers defer Rollback, which does nothing after Commit.
type Transaction struct {
	*sql.Tx
	connection *Connection
	// immediate is whether the transaction took the write lock when it
	// began.
	immediate              bool
	decisionCardsWithdrawn bool
}

// Commit commits the transaction. Inside a writer job it first checks the
// state the job would publish, and rolls back when that state is invalid.
func (t *Transaction) Commit() error {
	defer t.ended()
	err := t.connection.commitChecked(t)
	if err == nil && t.decisionCardsWithdrawn {
		decisionCardsWriteRevision.Add(1)
	}
	return err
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

// Queryer is what a function that takes Rust's `&Connection` needs when it
// only runs statements: *Connection, *Transaction and the store's readers
// all provide it.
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

// OpenConnection is rusqlite's Connection::open: path read-write, created
// when missing, with the defaults of Rust's bundled SQLite (deferred
// transactions, no busy timeout, foreign keys enforced).
func OpenConnection(path string) (*Connection, error) {
	return openConnectionWith(path, "mode=rwc")
}

// OpenConnectionReadOnly is rusqlite's Connection::open_with_flags with
// SQLITE_OPEN_READ_ONLY: an existing database, never written or created.
func OpenConnectionReadOnly(path string) (*Connection, error) {
	return openConnectionWith(path, "mode=ro")
}

// OpenConnectionReadWrite is rusqlite's Connection::open_with_flags with
// SQLITE_OPEN_READ_WRITE and no SQLITE_OPEN_CREATE: an existing database.
func OpenConnectionReadWrite(path string) (*Connection, error) {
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
// execute_batch. A statement outside a transaction commits itself, so in a
// writer job it gets a transaction, whose Commit can check it first. Any
// other statement runs as it is given: BEGIN, VACUUM and some pragmas fail,
// or do nothing, inside a transaction.
func (c *Connection) Exec(query string, args ...any) (sql.Result, error) {
	if c.open != nil || c.observed == nil {
		return c.conn.ExecContext(context.Background(), query, args...)
	}
	if c.observed.beginOutsideJobs() {
		defer c.observed.endOutsideJobs()
		return c.conn.ExecContext(context.Background(), query, args...)
	}
	transaction, err := c.BeginWith(TransactionImmediate)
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
	c.open = &Transaction{Tx: transaction, connection: c, immediate: behavior == TransactionImmediate}
	return c.open, nil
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

// isAutocommit is rusqlite's is_autocommit: whether the connection is
// outside any transaction. database/sql does not expose
// sqlite3_get_autocommit, so it asks SQLite: BEGIN fails inside a
// transaction and is rolled back at once outside one.
func (c *Connection) isAutocommit() bool {
	if _, err := c.conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		return false
	}
	_, err := c.conn.ExecContext(context.Background(), "ROLLBACK")
	return err == nil
}

// --- schema.rs ---

const compatibilityMetadataVersion int64 = 30

func migrateOrchestratorPolicies(transaction *Transaction) error {
	for _, step := range [][2]string{
		{
			`SELECT session_id, subagents FROM sessions WHERE supervisors = 1 AND subagents IS NOT NULL`,
			`UPDATE sessions SET subagents = ?2 WHERE session_id = ?1`,
		},
		{
			`SELECT p.profile_id, p.policy FROM subagent_preference p
             JOIN supervisor_preference s ON s.profile_id = p.profile_id WHERE s.enabled = 1`,
			`UPDATE subagent_preference SET policy = ?2 WHERE profile_id = ?1`,
		},
	} {
		selectSQL, updateSQL := step[0], step[1]
		rows, err := transaction.Query(selectSQL)
		if err != nil {
			return err
		}
		type stored struct{ id, json string }
		var policies []stored
		for rows.Next() {
			var row stored
			if err := rows.Scan(&row.id, &row.json); err != nil {
				rows.Close()
				return err
			}
			policies = append(policies, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, row := range policies {
			policy, err := core.ParseStoredPolicy(row.json)
			if err != nil {
				return fmt.Errorf("read sub-agent policy for %s: %w", row.id, err)
			}
			if policy.Mode == core.SubagentPolicyMjolnir {
				policy.Orchestrators = true
				encoded, err := eventsSerdeText(json.Marshal(policy))
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(updateSQL, row.id, encoded); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

type schemaState struct {
	revision          int64
	minimumCompatible *int64
}

func (s schemaState) ensureSupported() error {
	return s.ensureSupportedBy(schemaVersion)
}

func (s schemaState) ensureSupportedBy(supported int64) error {
	var reason core.StoreSchemaMismatchReason
	switch {
	case s.revision < supported:
		reason = core.StoreSchemaMismatchReasonNeedsMigration{}
	case s.minimumCompatible != nil:
		if *s.minimumCompatible <= supported {
			return nil
		}
		reason = core.StoreSchemaMismatchReasonIncompatible{MinimumCompatible: *s.minimumCompatible}
	default:
		reason = core.StoreSchemaMismatchReasonInvalidCompatibilityMetadata{}
	}
	return core.StoreSchemaMismatch{Found: s.revision, Supported: supported, Reason: reason}
}

// schemaMismatchCause is anyhow's `error.context(mismatch)`: the typed
// mismatch is what the error says and what errors.As finds, and the SQLite
// failure that revealed it stays in the chain.
type schemaMismatchCause struct {
	mismatch core.StoreSchemaMismatch
	cause    error
}

func (e schemaMismatchCause) Error() string {
	return e.mismatch.Error() + ": " + e.cause.Error()
}

func (e schemaMismatchCause) Unwrap() []error {
	return []error{e.mismatch, e.cause}
}

// schemaFailureIsStructural is whether reading the compatibility metadata
// failed because of the schema itself. Missing tables/columns and invalid
// field types are structural: rusqlite reports the first as SQLite's
// generic error code (its ErrorCode::Unknown) and the second without any
// SQLite code. Busy, I/O, and interruption errors are not evidence of an
// incompatible migration.
func schemaFailureIsStructural(err error) bool {
	var failure *sqlite.Error
	if !errors.As(err, &failure) {
		return true
	}
	switch failure.Code() & 0xff {
	case sqlite3.SQLITE_INTERNAL, sqlite3.SQLITE_PERM, sqlite3.SQLITE_ABORT,
		sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_NOMEM,
		sqlite3.SQLITE_READONLY, sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_IOERR,
		sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTFOUND, sqlite3.SQLITE_FULL,
		sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_PROTOCOL, sqlite3.SQLITE_SCHEMA,
		sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_MISMATCH,
		sqlite3.SQLITE_MISUSE, sqlite3.SQLITE_NOLFS, sqlite3.SQLITE_AUTH,
		sqlite3.SQLITE_RANGE, sqlite3.SQLITE_NOTADB:
		return false
	}
	return true
}

// schemaOptionalInteger is rusqlite's Option<i64> read: NULL or an INTEGER,
// and an invalid column type for anything else.
func schemaOptionalInteger(value any) (*int64, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case int64:
		return &v, nil
	}
	return nil, fmt.Errorf("invalid column type %T for an integer", value)
}

// readSchemaState reads the revision, ledger, and compatibility floor, which
// must describe one snapshot. A missing floor is only legitimate before
// compatibility was introduced.
func readSchemaState(connection *Connection, dataVersion ...*int64) (schemaState, error) {
	snapshot, err := connection.Begin()
	if err != nil {
		return schemaState{}, fmt.Errorf("start database compatibility snapshot: %w", err)
	}
	defer snapshot.Rollback()
	if len(dataVersion) != 0 {
		if err := snapshot.QueryRow("PRAGMA data_version").Scan(dataVersion[0]); err != nil {
			return schemaState{}, fmt.Errorf("read database data version: %w", err)
		}
	}
	var revision int64
	if err := snapshot.QueryRow("PRAGMA user_version").Scan(&revision); err != nil {
		return schemaState{}, fmt.Errorf("read database migration revision: %w", err)
	}
	var minimumCompatible *int64
	if revision >= compatibilityMetadataVersion {
		invalid := core.StoreSchemaMismatch{
			Found:     revision,
			Supported: schemaVersion,
			Reason:    core.StoreSchemaMismatchReasonInvalidCompatibilityMetadata{},
		}
		var count int64
		var singleton, floor, recorded *int64
		err := func() error {
			var rawSingleton, rawFloor, rawRecorded any
			if err := snapshot.QueryRow(`SELECT count(*), min(singleton), min(minimum_compatible_version),
                    (SELECT max(version) FROM schema_migrations)
             FROM schema_compatibility`).Scan(&count, &rawSingleton, &rawFloor, &rawRecorded); err != nil {
				return err
			}
			var err error
			if singleton, err = schemaOptionalInteger(rawSingleton); err != nil {
				return err
			}
			if floor, err = schemaOptionalInteger(rawFloor); err != nil {
				return err
			}
			recorded, err = schemaOptionalInteger(rawRecorded)
			return err
		}()
		if err != nil {
			// Missing tables/columns and invalid field types are
			// structural. Busy, I/O, and interruption errors are not
			// evidence of an incompatible migration.
			if schemaFailureIsStructural(err) {
				return schemaState{}, schemaMismatchCause{mismatch: invalid, cause: err}
			}
			return schemaState{}, fmt.Errorf("read database compatibility metadata: %w", err)
		}
		if count != 1 ||
			singleton == nil || *singleton != 1 ||
			recorded == nil || *recorded != revision ||
			floor == nil || *floor < compatibilityMetadataVersion || *floor > revision {
			return schemaState{}, invalid
		}
		minimumCompatible = floor
	}
	if err := snapshot.Commit(); err != nil {
		return schemaState{}, fmt.Errorf("finish database compatibility snapshot: %w", err)
	}
	return schemaState{revision: revision, minimumCompatible: minimumCompatible}, nil
}

func DatabasePath() string {
	return core.CurrentDataLayout().Database()
}

// CheckReadCompatibility verifies that this client can read the daemon's
// store without creating or migrating it. Startup must pass this gate before
// handing out a connection, even when an older daemon happens to speak the
// same wire protocol.
func CheckReadCompatibility() error {
	reader, err := openReaderStrict(DatabasePath())
	if err != nil {
		return err
	}
	reader.Close()
	return nil
}

// openWriter is a writer-capable connection whose transactions take the WAL
// write lock at `BEGIN`, where the busy handler applies. A DEFERRED
// transaction that has already read cannot wait: SQLite only calls the busy
// handler when the connection holds no transaction, so the upgrade to a
// write returns `SQLITE_BUSY` at once (issue 1117).
func openWriter(path string) (*Connection, error) {
	connection, err := openWritable(path)
	if err != nil {
		return nil, err
	}
	connection.SetTransactionBehavior(TransactionImmediate)
	return connection, nil
}

// schemaPathParent is Rust's Path::parent: the path without its last
// component, "" for a bare file name, and false for a root or empty path.
func schemaPathParent(path string) (string, bool) {
	trimmed := strings.TrimRight(path, string(filepath.Separator)+"/") //nolint:staticcheck // SA1024: distinct on Windows
	volume := filepath.VolumeName(path)
	if trimmed == "" || trimmed == volume {
		return "", false
	}
	directory, _ := filepath.Split(trimmed)
	if directory == "" {
		return "", true
	}
	return filepath.Clean(directory), true
}

// storeBusyTimeout is rusqlite's busy_timeout(Duration::from_secs(5)).
const storeBusyTimeout = "PRAGMA busy_timeout = 5000;"

// readStoreFenceAt is the fence recorded in the store at path, read without
// creating, migrating, or writing anything. A missing database is unfenced.
// This reads the table directly, with no schema check, so any build can see
// a fence.
func readStoreFenceAt(path string) (*StoreFenceRecord, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	connection, err := openConnectionWith(path, "mode=ro")
	if err != nil {
		return nil, fmt.Errorf("open Mjolnir database read-only %s: %w", path, err)
	}
	defer connection.Close()
	if _, err := connection.Exec(storeBusyTimeout); err != nil {
		return nil, err
	}
	if _, err := connection.Exec("PRAGMA query_only = ON;"); err != nil {
		return nil, err
	}
	return readStoreFence(connection)
}

func openWritable(path string) (*Connection, error) {
	return openWritableCheckingFence(path, true)
}

// openWritableIgnoringFence is openWritable for `mj daemon fence` and
// `unfence`, which write the fence itself and so must open a fenced store.
// Migrates it like any writable open.
func openWritableIgnoringFence(path string) (*Connection, error) {
	return openWritableCheckingFence(path, false)
}

func openWritableCheckingFence(path string, refuseFenced bool) (*Connection, error) {
	// A writable open migrates the store, so this is where the decision
	// belongs: test binaries reach it without the controller lock.
	if store, ok := schemaPathParent(path); ok {
		if err := core.EnsureMayControlStore(store, "open this database for writing"); err != nil {
			return nil, err
		}
		if store != "" {
			if err := core.CreateOwnerOnlyDirectory(store); err != nil {
				return nil, fmt.Errorf("create Mjolnir data directory %s: %w", store, err)
			}
		}
	}
	if runtime.GOOS == "windows" {
		if err := core.PreparePrivateDatabase(path); err != nil {
			return nil, err
		}
	}
	connection, err := OpenConnection(path)
	if err != nil {
		return nil, fmt.Errorf("open Mjolnir database %s: %w", path, err)
	}
	if err := func() error {
		if err := verifySchemaOnce(path, connection, refuseFenced); err != nil {
			return err
		}
		return observeConnection(connection, path)
	}(); err != nil {
		_ = connection.Close()
		return nil, err
	}
	return connection, nil
}

func open(path string) (*Connection, error) {
	return openWriter(path)
}

// openReader opens an existing database without permitting schema or data
// mutation. Client processes use this path so an accidental write fails
// locally instead of competing with the daemon's writer. Callers Close the
// reader when done, as Rust drops it.
func openReader(path string) (*reader, error) {
	r, err := openReadOnlyReader(path)
	if err == nil || !core.TestFixturesEnabled() || !shouldBootstrapTestReader(err) {
		return r, err
	}
	// Downstream test fixtures routinely call store readers on a fresh or
	// replaced TempDir store before any writer has created or migrated
	// mj.sqlite3 (matching Rust's open_reader when test_fixtures_enabled() is
	// true). Bootstrap once with openWritable (which coordinates WAL
	// conversion and migration under verifiedSchemas.Lock(), with home nil so
	// Close closes the writable handle cleanly); every later read on the
	// initialized store succeeds on the read-only path above.
	connection, writeErr := openWritable(path)
	if writeErr != nil {
		return nil, writeErr
	}
	return &reader{Connection: connection}, nil
}

// openReadOnlyReader opens a read-only reader on an existing store, pooling
// everywhere except inside synctest bubbles and Windows test fixtures.
func openReadOnlyReader(path string) (*reader, error) {
	if inSynctestBubble() || (runtime.GOOS == "windows" && core.TestFixturesEnabled()) {
		// Test-only unpooled reads: inside a synctest bubble a pooled
		// connection's database/sql opener goroutine would be stranded at
		// bubble exit, and on Windows an idle pooled handle blocks
		// t.TempDir() cleanup. Production (fixtures disabled) always
		// pools, on every OS. Home is nil, so Close closes the connection
		// instead of parking it in idleReaders.
		connection, err := openReadOnlyConnection(path)
		if err != nil {
			return nil, err
		}
		return &reader{Connection: connection}, nil
	}
	return openReaderStrict(path)
}

// shouldBootstrapTestReader reports whether a failed read-only open under
// test fixtures only lacked an initialized store (missing file or pre-migration
// schema), decided strictly from the open error itself rather than a separate
// stat. Future-incompatible or corrupted stores are never masked.
func shouldBootstrapTestReader(err error) bool {
	var failure *sqlite.Error
	if errors.As(err, &failure) && failure.Code()&0xff == sqlite3.SQLITE_CANTOPEN {
		return true
	}
	var mismatch core.StoreSchemaMismatch
	if errors.As(err, &mismatch) {
		_, needsMigration := mismatch.Reason.(core.StoreSchemaMismatchReasonNeedsMigration)
		return needsMigration
	}
	return false
}

// idleReadersPerStore is the idle read-only connections kept per database
// file. Each new connection parses the whole schema on its first query,
// which cost about 8 ms of CPU; a daemon serving many readers spent most of
// its time doing that.
const idleReadersPerStore = 8

// storeIdentity is which file a connection was opened on. A pooled
// connection is handed out again only while the path still names that file,
// so a store that was removed and created again under the same path is never
// read through a connection to the old one. The idle connection keeps the
// old file open, so a new file cannot be given its inode. Elsewhere than
// Unix, SQLite's own sharing mode keeps an open store from being replaced, so
// the path alone identifies it and both fields stay zero.
type storeIdentity struct {
	device uint64
	inode  uint64
}

type idleReader struct {
	connection  *Connection
	identity    storeIdentity
	dataVersion int64
}

// idleReaders is the one owner of this process's read-only store
// connections.
var idleReaders struct {
	sync.Mutex
	byPath map[string][]idleReader
}

// openedReaders counts the read-only connections this process opened rather
// than reused. Rust keeps it per test thread; Go tests that read it must not
// run in parallel.
var openedReaders atomic.Uint64

// reader is a read-only store connection. Close returns the connection to
// the idle set for its store, unless it is still inside a transaction.
type reader struct {
	*Connection
	home *readerHome
}

type readerHome struct {
	path        string
	identity    storeIdentity
	dataVersion int64
}

func (r *reader) String() string { //l10n:ignore debug form for logs and test failures
	if r.home == nil {
		return "Reader { home: None, .. }"
	}
	return fmt.Sprintf("Reader { home: Some((%q, %+v)), .. }", r.home.path, r.home.identity)
}

// Close is Rust's Drop for Reader: it returns the connection to its store's
// idle set, or closes it when it has no home, is inside a transaction, or
// the set is full. The reader is unusable afterwards.
func (r *reader) Close() {
	connection, home := r.Connection, r.home
	r.Connection, r.home = nil, nil
	if connection == nil {
		return
	}
	if home == nil || !connection.isAutocommit() {
		_ = connection.Close()
		return
	}
	type sweepCandidate struct {
		path       string
		identities []storeIdentity
	}
	var candidates []sweepCandidate
	idleReaders.Lock()
	if idleReaders.byPath == nil {
		idleReaders.byPath = map[string][]idleReader{}
	}
	readers, existed := idleReaders.byPath[home.path]
	if !existed {
		// Snapshot other pooled paths so filesystem probes run outside
		// idleReaders.Lock() and a slow filesystem cannot stall other stores.
		for otherPath, otherReaders := range idleReaders.byPath {
			if len(otherReaders) == 0 {
				delete(idleReaders.byPath, otherPath)
				continue
			}
			ids := make([]storeIdentity, 0, len(otherReaders))
			for _, idle := range otherReaders {
				if !slices.Contains(ids, idle.identity) {
					ids = append(ids, idle.identity)
				}
			}
			candidates = append(candidates, sweepCandidate{path: otherPath, identities: ids})
		}
	}
	if len(readers) >= idleReadersPerStore {
		idleReaders.Unlock()
		_ = connection.Close()
	} else {
		idleReaders.byPath[home.path] = append(readers, idleReader{connection: connection, identity: home.identity, dataVersion: home.dataVersion})
		idleReaders.Unlock()
	}
	if len(candidates) == 0 {
		return
	}
	// Probe outside the lock, then evict only the specific observed stale
	// identities so a newly recreated file at the same path is never touched.
	type evictedIdentity struct {
		path     string
		identity storeIdentity
	}
	var evicted []evictedIdentity
	for _, candidate := range candidates {
		current, ok := storeIdentityOf(candidate.path)
		for _, id := range candidate.identities {
			if !ok || current != id {
				evicted = append(evicted, evictedIdentity{path: candidate.path, identity: id})
			}
		}
	}
	if len(evicted) == 0 {
		return
	}
	var stale []*Connection
	idleReaders.Lock()
	for _, target := range evicted {
		otherReaders, present := idleReaders.byPath[target.path]
		if !present {
			continue
		}
		kept := otherReaders[:0]
		for _, idle := range otherReaders {
			if idle.identity == target.identity {
				stale = append(stale, idle.connection)
			} else {
				kept = append(kept, idle)
			}
		}
		if len(kept) == 0 {
			delete(idleReaders.byPath, target.path)
		} else {
			idleReaders.byPath[target.path] = kept
		}
	}
	idleReaders.Unlock()
	for _, conn := range stale {
		_ = conn.Close()
	}
}

// reuseIdleReader takes an idle connection to the file path names now, and
// closes the ones to a file it no longer names.
func reuseIdleReader(path string, identity storeIdentity) *idleReader {
	idleReaders.Lock()
	defer idleReaders.Unlock()
	readers, ok := idleReaders.byPath[path]
	if !ok {
		return nil
	}
	// A connection to a file the path no longer names is dropped here.
	kept := readers[:0]
	for _, idle := range readers {
		if idle.identity == identity {
			kept = append(kept, idle)
		} else {
			_ = idle.connection.Close()
		}
	}
	if len(kept) == 0 {
		idleReaders.byPath[path] = kept
		return nil
	}
	reused := kept[len(kept)-1]
	idleReaders.byPath[path] = kept[:len(kept)-1]
	return &reused
}

// discardIdleReaders closes and drops every idle pooled reader for path.
// DatabaseWriterOwner.Shutdown calls this so stopping a store releases all
// open read-only handles to its file.
func discardIdleReaders(path string) {
	idleReaders.Lock()
	readers := idleReaders.byPath[path]
	delete(idleReaders.byPath, path)
	idleReaders.Unlock()
	for _, idle := range readers {
		_ = idle.connection.Close()
	}
}

// inSynctestBubble reports whether the caller runs inside a
// testing/synctest bubble. Go's synctest initializes every bubble's fake
// clock at 2000-01-01T00:00:00Z, so gating on core.TestFixturesEnabled()
// keeps production at zero cost while deterministically isolating bubbles
// from the global reader pool (no stranded database/sql opener goroutine).
func inSynctestBubble() bool {
	return core.TestFixturesEnabled() && time.Now().Year() < 2020
}

// checkSchemaSupported is readSchemaState + ensureSupported: a checkout
// refuses a store another build migrated, new connection or reused alike.
func checkSchemaSupported(connection *Connection, dataVersion ...*int64) error {
	state, err := readSchemaState(connection, dataVersion...)
	if err == nil {
		err = state.ensureSupported()
	}
	return err
}

// openReadOnlyConnection opens a new read-only connection to path with the
// strict readers' pragmas and verifies its schema. Holding the per-store init
// read lock coordinates the initial schema probe with verifySchemaOnce's WAL
// conversion on the same database without stalling independent stores. The one
// setup for both openReaderStrict's misses and openReader's unpooled test
// reads; callers own the connection (pooled or closed on return, by home).
func openReadOnlyConnection(path string, dataVersion ...*int64) (*Connection, error) {
	initMu, release := acquireStoreInitLock(schemaCacheKey(path))
	defer release()
	initMu.RLock()
	defer initMu.RUnlock()
	connection, err := openConnectionWith(path, "mode=ro")
	if err != nil {
		return nil, fmt.Errorf("open Mjolnir database read-only %s: %w", path, err)
	}
	if _, err := connection.Exec(storeBusyTimeout); err != nil {
		_ = connection.Close()
		return nil, err
	}
	if _, err := connection.Exec(`PRAGMA foreign_keys = ON;
                 PRAGMA query_only = ON;`); err != nil {
		_ = connection.Close()
		return nil, err
	}
	if err := checkSchemaSupported(connection, dataVersion...); err != nil {
		_ = connection.Close()
		return nil, err
	}
	return connection, nil
}

// openReaderStrict pools read-only connections while their store identity
// remains the same. A changed data version triggers a full schema check.
func openReaderStrict(path string) (*reader, error) {
	identity, known := storeIdentityOf(path)
	var connection *Connection
	var dataVersion int64 = -1
	var idle *idleReader
	if known {
		idle = reuseIdleReader(path, identity)
	}
	if idle == nil {
		opened, err := openReadOnlyConnection(path, &dataVersion)
		if err != nil {
			return nil, err
		}
		openedReaders.Add(1)
		connection = opened
	} else {
		connection = idle.connection
		var current int64
		if err := connection.QueryRow("PRAGMA data_version").Scan(&current); err != nil {
			_ = connection.Close()
			return nil, err
		}
		dataVersion = idle.dataVersion
		if current != dataVersion {
			state, err := readSchemaState(connection, &dataVersion)
			if err == nil {
				err = state.ensureSupported()
			}
			if err != nil {
				_ = connection.Close()
				return nil, err
			}
		}
	}
	reader := &reader{Connection: connection}
	if known {
		reader.home = &readerHome{path: path, identity: identity, dataVersion: dataVersion}
	}
	return reader, nil
}

type storeInitEntry struct {
	mu   sync.RWMutex
	refs int
}

// verifiedSchemas is the databases this process has already migrated. A
// controller owns its store exclusively (`ControllerStoreGuard`), so a
// schema verified once stays verified and later connections skip the
// migration probes entirely. Its mutex guards only the in-memory maps; per-path
// WAL conversion and read-only probe coordination uses the refcounted RWMutex
// in locks so independent stores never block one another.
var verifiedSchemas struct {
	sync.Mutex
	paths map[string]struct{}
	locks map[string]*storeInitEntry
}

// acquireStoreInitLock returns the per-database RWMutex coordinating
// verifySchemaOnce (write lock) with fresh openReadOnlyConnection probes (read
// lock). Callers must invoke release after unlocking the returned RWMutex.
func acquireStoreInitLock(key string) (*sync.RWMutex, func()) {
	verifiedSchemas.Lock()
	if verifiedSchemas.locks == nil {
		verifiedSchemas.locks = map[string]*storeInitEntry{}
	}
	entry := verifiedSchemas.locks[key]
	if entry == nil {
		entry = &storeInitEntry{}
		verifiedSchemas.locks[key] = entry
	}
	entry.refs++
	verifiedSchemas.Unlock()
	return &entry.mu, func() {
		verifiedSchemas.Lock()
		entry.refs--
		if entry.refs == 0 && verifiedSchemas.locks[key] == entry {
			delete(verifiedSchemas.locks, key)
		}
		verifiedSchemas.Unlock()
	}
}

// schemaCacheKey is the stable cache identity for a database. The file and
// immediate parent directory may not exist yet, so canonicalize the nearest
// existing ancestor and reattach any missing trailing segments; symlinked
// temp roots (such as /var -> /private/var on macOS) then resolve to the same
// key before and after directory creation. A `..` after a link is resolved
// first, as the system resolves it, because the parent and the walk below
// remove `name/..` as text.
func schemaCacheKey(path string) string {
	resolved := core.ResolveParentSteps(path)
	parent, ok := schemaPathParent(resolved)
	name := filepath.Base(resolved)
	if !ok || parent == "" || name == ".." || name == "." || name == string(filepath.Separator) {
		return path
	}
	canonical, err := canonicalizeThroughMissing(parent)
	if err != nil {
		return path
	}
	return filepath.Join(canonical, name)
}

func canonicalizeThroughMissing(dir string) (string, error) {
	clean := filepath.Clean(dir)
	var tail []string
	for {
		if canonical, err := core.Canonicalize(clean); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, canonical)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
		parent := filepath.Dir(clean)
		if parent == clean {
			return "", os.ErrNotExist
		}
		tail = append(tail, filepath.Base(clean))
		clean = parent
	}
}

// verifySchemaOnce runs the migration ladder the first time this process
// opens a database. Later opens confirm compatibility without repeating
// schema repairs. A database behind this build is migrated again, so a
// recreated file under a reused path still converges. Compatible future
// stores are never repaired.
func verifySchemaOnce(path string, connection *Connection, refuseFenced bool) error {
	key := schemaCacheKey(path)
	initMu, release := acquireStoreInitLock(key)
	defer release()
	initMu.Lock()
	defer initMu.Unlock()
	// Run every connection pragma, fence probe, and WAL conversion under this
	// store's init lock so no connection holds a shared rollback-journal lock
	// (for instance from PRAGMA synchronous = FULL or readStoreFence) while
	// another connection on the same store executes PRAGMA journal_mode = WAL.
	if _, err := connection.Exec(storeBusyTimeout); err != nil {
		return err
	}
	if refuseFenced {
		fence, err := readStoreFence(connection)
		if err != nil {
			return err
		}
		if fence != nil {
			dataDir, _ := schemaPathParent(path)
			return fence.Refusal(dataDir)
		}
	}
	// Converting a fresh file to WAL fails at once with SQLITE_BUSY, without
	// the busy handler, while another connection is migrating it. This lock
	// is what keeps first opens of the same store from overlapping, so the
	// conversion belongs under it. Once the file is WAL the pragma only reads
	// the mode.
	if _, err := connection.Exec("PRAGMA journal_mode = WAL;"); err != nil {
		return err
	}
	if _, err := connection.Exec(`PRAGMA foreign_keys = ON;
         PRAGMA synchronous = FULL;`); err != nil {
		return err
	}
	state, err := readSchemaState(connection)
	if err != nil {
		return err
	}
	verifiedSchemas.Lock()
	_, verified := verifiedSchemas.paths[key]
	verifiedSchemas.Unlock()
	if state.revision > schemaVersion || (state.revision == schemaVersion && verified) {
		// An older build must never run its repairs against a newer schema.
		return state.ensureSupported()
	}
	// Holding the per-store lock across the ladder keeps two first opens of the
	// same database from running the additive migration steps against each other.
	root := sessionsRootFor(path)
	if err := migrateSchema(connection, &root); err != nil {
		return err
	}
	state, err = readSchemaState(connection)
	if err != nil {
		return err
	}
	if err := state.ensureSupported(); err != nil {
		return err
	}
	verifiedSchemas.Lock()
	if verifiedSchemas.paths == nil {
		verifiedSchemas.paths = map[string]struct{}{}
	}
	verifiedSchemas.paths[key] = struct{}{}
	verifiedSchemas.Unlock()
	return nil
}

// migrateOriginDeltaArchives: new stores start at the revision Mjolnir 2.7.2
// shipped. Existing stores retain the complete migration path, even when
// users skip many releases.
func migrateOriginDeltaArchives(connection *Connection) error {
	_, err := connection.Exec(`BEGIN IMMEDIATE;
        UPDATE schema_compatibility SET minimum_compatible_version = 144 WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES (144, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
        PRAGMA user_version = 144;
        COMMIT;`)
	return err
}

// baselineSchemaVersion is the revision a fresh store is created at directly
// from baseline.sql. Existing stores keep the complete forward migration path
// below it.
const baselineSchemaVersion int64 = 185

// baselineMinimumCompatibleVersion is the compatibility floor a fresh
// baseline store records. Revision 185 was a breaking change, so a store
// created from this baseline rejects older builds.
const baselineMinimumCompatibleVersion int64 = 185

// legacyBaselineSchemaVersion is the historical revision-33 baseline that
// stores written by Mjolnir 2.7.2 and older migrate through before the
// current ladder continues.
const legacyBaselineSchemaVersion int64 = 33

// accountingMigrationSQL is the data changes from the original accounting
// revision 67, also needed when upgrading the independently published
// project-catalog revision 67.
const accountingMigrationSQL = `
            ALTER TABLE session_turn_usage RENAME TO old_session_turn_usage;
            CREATE TABLE session_turn_usage (
                session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                command_id TEXT NOT NULL,
                completed_ordinal INTEGER NOT NULL,
                turn_start_position INTEGER,
                body TEXT NOT NULL,
                PRIMARY KEY(session_id, command_id)
            );
            INSERT INTO session_turn_usage SELECT * FROM old_session_turn_usage;
            DROP TABLE old_session_turn_usage;
            CREATE INDEX session_turn_usage_order ON session_turn_usage(session_id, completed_ordinal);
            ALTER TABLE session_provider_cost RENAME TO old_session_provider_cost;
            CREATE TABLE session_provider_cost (
                session_id TEXT PRIMARY KEY REFERENCES session_contexts(session_id),
                body TEXT NOT NULL
            );
            INSERT INTO session_provider_cost SELECT * FROM old_session_provider_cost;
            DROP TABLE old_session_provider_cost;
            CREATE TABLE subagent_accounting (
                child_session_id TEXT PRIMARY KEY REFERENCES session_contexts(session_id),
                parent_session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                task_name TEXT NOT NULL,
                CHECK(child_session_id <> parent_session_id)
            ) STRICT;
            CREATE INDEX subagent_accounting_parent ON subagent_accounting(parent_session_id);
            INSERT INTO subagent_accounting SELECT child_session_id, parent_session_id,
                json_extract(record_json, '$.task_name') FROM subagent_sessions;
            CREATE TABLE session_turn_selections (
                session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                command_id TEXT NOT NULL,
                model TEXT,
                effort TEXT,
                PRIMARY KEY(session_id, command_id)
            ) STRICT;
`

// The SQL files schema.rs includes with include_str!, copied from
// mj-store/src/database/.
var (
	//go:embed data/database/baseline.sql
	baselineSQL string
	//go:embed data/database/environments.sql
	environmentsSQL string
	//go:embed data/database/web_push.sql
	webPushSQL string
	//go:embed data/database/web_push_entries.sql
	webPushEntriesSQL string
	//go:embed data/database/alert_events.sql
	alertEventsSQL string
)

// schemaRowExists is rusqlite's Statement::exists: whether query returns a
// row.
func schemaRowExists(connection Queryer, query string, args ...any) (bool, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return false, err
	}
	found := rows.Next()
	return found, errors.Join(rows.Err(), rows.Close())
}

// schemaObjects is the stored SQL of the indexes and triggers query selects.
func schemaObjects(transaction *Transaction, query string, args ...any) ([]string, error) {
	rows, err := transaction.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var objects []string
	for rows.Next() {
		var object string
		if err := rows.Scan(&object); err != nil {
			rows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	return objects, errors.Join(rows.Err(), rows.Close())
}

// migrationTuningGuard is temporary SQLite tuning active only while
// migrateSchema runs.
//
// The daemon holds ControllerStoreGuard exclusively during startup
// migrations, so we can raise SQLite's page cache, temp store, mmap ceiling,
// index-sorter threads, and relax WAL per-step fsyncs for the migration
// ladder, then restore every setting (and fsync WAL once) before returning.
type migrationTuningGuard struct {
	connection          *Connection
	previousCacheSize   int64
	previousTempStore   int64
	previousMmapSize    *int64
	previousThreads     *int64
	previousSynchronous int64
	relaxedSynchronous  bool
	restored            bool
}

const (
	// migrationCacheSizeKiB is a 256 MiB page cache (allocated lazily by
	// SQLite as pages are touched, so small stores keep minimal heap while
	// multi-GB migrations avoid thrashing SQLite's 2 MiB default).
	migrationCacheSizeKiB int64 = -262_144
	// migrationMmapSizeBytes is a 1 GiB mmap ceiling (SQLite clamps to file
	// size; avoids read() syscalls during table scans and index builds).
	migrationMmapSizeBytes int64 = 1_073_741_824
	// migrationSorterThreads is up to 4 SQLite sorter worker threads for
	// `CREATE INDEX` (clamped by SQLite to `SQLITE_MAX_WORKER_THREADS`).
	migrationSorterThreads int64 = 4
)

// schemaPragmaValue is rusqlite's pragma_query_value: the first column of
// the pragma's first row, or found false when it returns no row.
func schemaPragmaValue(connection Queryer, name string, value any) (found bool, err error) {
	err = connection.QueryRow("PRAGMA " + name).Scan(value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func enterMigrationTuning(connection *Connection) (*migrationTuningGuard, error) {
	var journalMode string
	if _, err := schemaPragmaValue(connection, "journal_mode", &journalMode); err != nil {
		return nil, err
	}
	guard := &migrationTuningGuard{connection: connection}
	if _, err := schemaPragmaValue(connection, "cache_size", &guard.previousCacheSize); err != nil {
		return nil, err
	}
	if _, err := schemaPragmaValue(connection, "temp_store", &guard.previousTempStore); err != nil {
		return nil, err
	}
	// `:memory:` databases return no row for `PRAGMA mmap_size`, and builds
	// without worker-thread support may return no row for `PRAGMA threads`.
	var mmapSize, threads int64
	if found, err := schemaPragmaValue(connection, "mmap_size", &mmapSize); err != nil {
		return nil, err
	} else if found {
		guard.previousMmapSize = &mmapSize
	}
	if found, err := schemaPragmaValue(connection, "threads", &threads); err != nil {
		return nil, err
	} else if found {
		guard.previousThreads = &threads
	}
	if _, err := schemaPragmaValue(connection, "synchronous", &guard.previousSynchronous); err != nil {
		return nil, err
	}

	autocommit := connection.isAutocommit()
	relaxSynchronous := strings.EqualFold(journalMode, "wal") && guard.previousSynchronous >= 2 && autocommit
	batch := fmt.Sprintf("PRAGMA cache_size = %d;", migrationCacheSizeKiB)
	if guard.previousMmapSize != nil {
		batch += fmt.Sprintf(" PRAGMA mmap_size = %d;", migrationMmapSizeBytes)
	}
	if guard.previousThreads != nil {
		batch += fmt.Sprintf(" PRAGMA threads = %d;", migrationSorterThreads)
	}
	if autocommit {
		batch += " PRAGMA temp_store = MEMORY;"
	}
	if relaxSynchronous {
		batch += " PRAGMA synchronous = NORMAL;"
	}
	if _, err := connection.Exec(batch); err != nil {
		return nil, err
	}
	guard.relaxedSynchronous = relaxSynchronous
	return guard, nil
}

func (g *migrationTuningGuard) restorePragmas() error {
	batch := fmt.Sprintf("PRAGMA cache_size = %d;", g.previousCacheSize)
	if g.previousMmapSize != nil {
		batch += fmt.Sprintf(" PRAGMA mmap_size = %d;", *g.previousMmapSize)
	}
	if g.previousThreads != nil {
		batch += fmt.Sprintf(" PRAGMA threads = %d;", *g.previousThreads)
	}
	if g.connection.isAutocommit() {
		batch += fmt.Sprintf(" PRAGMA temp_store = %d;", g.previousTempStore)
		if g.relaxedSynchronous {
			batch += fmt.Sprintf(" PRAGMA synchronous = %d;", g.previousSynchronous)
		}
	}
	_, err := g.connection.Exec(batch)
	return err
}

func (g *migrationTuningGuard) finish() error {
	g.restored = true
	if err := g.restorePragmas(); err != nil {
		return err
	}
	if g.relaxedSynchronous && g.connection.isAutocommit() {
		// One tiny WAL commit under the restored synchronous=FULL flushes
		// every migration frame in `-wal` to disk without blocking startup
		// on a full WAL-to-main checkpoint copy.
		if _, err := g.connection.Exec(`BEGIN IMMEDIATE;
                 UPDATE schema_compatibility
                     SET minimum_compatible_version = minimum_compatible_version
                     WHERE singleton = 1;
                 COMMIT;`); err != nil {
			return err
		}
	}
	return nil
}

// release is Rust's Drop: a migration that failed restores the settings
// it could.
func (g *migrationTuningGuard) release() {
	if !g.restored {
		if err := g.restorePragmas(); err != nil {
			slog.Warn("could not restore SQLite PRAGMAs after failed migration", "error", err)
		}
	}
}

// hasForeignKeyViolationForTables checks foreign key integrity only for
// rebuiltTables and tables that declare a foreign key referencing one of
// them.
//
// Unscoped `PRAGMA foreign_key_check` scans every table in the database,
// including multi-GB tables such as `materialized_transcript_items` and
// `api_events`, even when rebuilding a small unrelated table.
func hasForeignKeyViolationForTables(connection Queryer, rebuiltTables []string) (bool, error) {
	tables, err := schemaStrings(connection, `SELECT name FROM sqlite_schema
             WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return false, err
	}
	rebuilt := func(name string) bool {
		for _, table := range rebuiltTables {
			if schemaASCIIEqualFold(table, name) {
				return true
			}
		}
		return false
	}
	for _, table := range tables {
		referencesRebuilt := rebuilt(table)
		if !referencesRebuilt {
			targets, err := schemaStrings(connection, `SELECT "table" FROM pragma_foreign_key_list(?1)`, table)
			if err != nil {
				return false, err
			}
			for _, target := range targets {
				if rebuilt(target) {
					referencesRebuilt = true
					break
				}
			}
		}
		if !referencesRebuilt {
			continue
		}
		quoted := strings.ReplaceAll(table, `"`, `""`)
		violated, err := schemaRowExists(connection, `PRAGMA foreign_key_check("`+quoted+`")`)
		if err != nil || violated {
			return violated, err
		}
	}
	return false, nil
}

// schemaStrings is the first column of every row query returns.
func schemaStrings(connection Queryer, query string, args ...any) ([]string, error) {
	rows, err := connection.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			rows.Close()
			return nil, err
		}
		values = append(values, value)
	}
	return values, errors.Join(rows.Err(), rows.Close())
}

// schemaASCIIEqualFold is Rust's str::eq_ignore_ascii_case.
func schemaASCIIEqualFold(left, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range len(left) {
		a, b := left[i], right[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// v153OptionalString is what a field read as an optional string held:
// null (or absent), a string, or another JSON value.
type v153OptionalString struct {
	kind int // v153Null, v153Text or v153Other
	text string
}

const (
	v153Null = iota
	v153Text
	v153Other
)

// v153Scanner reads one JSON document in a single pass, as serde_json's
// Deserializer::from_str does for the visitors of
// extractV153TranscriptMetadata: values the visitors read are parsed in
// full (strings decoded and checked, numbers evaluated), and values they
// ignore are only checked against the JSON grammar, as serde_json's
// ignore_value does.
type v153Scanner struct {
	s string
	i int
}

func (p *v153Scanner) whitespace() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\n', '\t', '\r':
			p.i++
		default:
			return
		}
	}
}

// peek is the next byte after whitespace, false at the end.
func (p *v153Scanner) peek() (byte, bool) {
	p.whitespace()
	if p.i >= len(p.s) {
		return 0, false
	}
	return p.s[p.i], true
}

func (p *v153Scanner) ident(word string) bool {
	if !strings.HasPrefix(p.s[p.i:], word) {
		return false
	}
	p.i += len(word)
	return true
}

func v153Hex(s string, at int) (rune, bool) {
	if at+4 > len(s) {
		return 0, false
	}
	var r rune
	for _, c := range []byte(s[at : at+4]) {
		switch {
		case '0' <= c && c <= '9':
			r = r<<4 | rune(c-'0')
		case 'a' <= c && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case 'A' <= c && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}

// str reads a string token at p.i (its opening quote). decode reads it in
// full: escapes decoded and surrogates required to pair, as serde_json's
// parse_str. Otherwise it is only checked, as ignore_str: control
// characters and malformed escapes fail, lone surrogates do not.
func (p *v153Scanner) str(decode bool) (string, bool) {
	p.i++
	var out []byte
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '"':
			p.i++
			if !decode {
				return "", true
			}
			if out == nil {
				return p.s[start : p.i-1], true
			}
			return string(out), true
		case c < 0x20:
			return "", false
		case c != '\\':
			if out != nil {
				out = append(out, c)
			}
			p.i++
			continue
		}
		if decode && out == nil {
			out = append([]byte{}, p.s[start:p.i]...)
		}
		if p.i+1 >= len(p.s) {
			return "", false
		}
		escape := p.s[p.i+1]
		p.i += 2
		var decoded byte
		switch escape {
		case '"', '\\', '/':
			decoded = escape
		case 'b':
			decoded = '\b'
		case 'f':
			decoded = '\f'
		case 'n':
			decoded = '\n'
		case 'r':
			decoded = '\r'
		case 't':
			decoded = '\t'
		case 'u':
			r, ok := v153Hex(p.s, p.i)
			if !ok {
				return "", false
			}
			p.i += 4
			if !decode {
				continue
			}
			if 0xDC00 <= r && r <= 0xDFFF {
				return "", false
			}
			if 0xD800 <= r && r <= 0xDBFF {
				if !strings.HasPrefix(p.s[p.i:], `\u`) {
					return "", false
				}
				low, ok := v153Hex(p.s, p.i+2)
				if !ok || low < 0xDC00 || low > 0xDFFF {
					return "", false
				}
				p.i += 6
				r = utf16.DecodeRune(r, low)
			}
			out = utf8.AppendRune(out, r)
			continue
		default:
			return "", false
		}
		if decode {
			out = append(out, decoded)
		}
	}
	return "", false
}

// number reads a number token. evaluate parses it as serde_json's
// deserialize_any does, failing when it is out of range, and reports whether
// it is non-zero; otherwise it is only checked against the grammar.
func (p *v153Scanner) number(evaluate bool) (nonZero bool, ok bool) {
	start := p.i
	if p.s[p.i] == '-' {
		p.i++
	}
	digits := func() int {
		begin := p.i
		for p.i < len(p.s) && '0' <= p.s[p.i] && p.s[p.i] <= '9' {
			p.i++
		}
		return p.i - begin
	}
	switch {
	case p.i < len(p.s) && p.s[p.i] == '0':
		p.i++
		if p.i < len(p.s) && '0' <= p.s[p.i] && p.s[p.i] <= '9' {
			return false, false
		}
	case p.i < len(p.s) && '1' <= p.s[p.i] && p.s[p.i] <= '9':
		digits()
	default:
		return false, false
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		if digits() == 0 {
			return false, false
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		if digits() == 0 {
			return false, false
		}
	}
	if !evaluate {
		return false, true
	}
	value, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if math.IsInf(value, 0) {
		// serde_json: number out of range.
		return false, false
	}
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return false, false
	}
	return value != 0, true
}

// ignore checks one value against the JSON grammar (serde_json's
// ignore_value; it has no nesting limit).
func (p *v153Scanner) ignore() bool {
	var stack []byte
	for {
		c, ok := p.peek()
		if !ok {
			return false
		}
		switch {
		case c == 'n':
			ok = p.ident("null")
		case c == 't':
			ok = p.ident("true")
		case c == 'f':
			ok = p.ident("false")
		case c == '-' || ('0' <= c && c <= '9'):
			_, ok = p.number(false)
		case c == '"':
			_, ok = p.str(false)
		case c == '[' || c == '{':
			p.i++
			stack = append(stack, c)
			// An empty container closes at once.
			next, more := p.peek()
			if !more {
				return false
			}
			if (c == '[' && next == ']') || (c == '{' && next == '}') {
				p.i++
				stack = stack[:len(stack)-1]
				break
			}
			if c == '{' && !p.key() {
				return false
			}
			continue
		default:
			return false
		}
		if !ok {
			return false
		}
		// After a value: close containers or move to the next member.
		for {
			if len(stack) == 0 {
				return true
			}
			next, more := p.peek()
			if !more {
				return false
			}
			frame := stack[len(stack)-1]
			switch {
			case next == ',':
				p.i++
				if frame == '{' && !p.key() {
					return false
				}
			case (frame == '[' && next == ']') || (frame == '{' && next == '}'):
				p.i++
				stack = stack[:len(stack)-1]
				continue
			default:
				return false
			}
			break
		}
	}
}

// key checks an object key and its colon inside an ignored object.
func (p *v153Scanner) key() bool {
	if c, ok := p.peek(); !ok || c != '"' {
		return false
	}
	if _, ok := p.str(false); !ok {
		return false
	}
	c, ok := p.peek()
	if !ok || c != ':' {
		return false
	}
	p.i++
	return true
}

// object reads an object whose keys are parsed in full, as serde_json's
// MapAccess does; member reads each value. It returns false when the input
// is malformed.
func (p *v153Scanner) object(member func(key string) bool) bool {
	p.i++
	c, ok := p.peek()
	if !ok {
		return false
	}
	if c == '}' {
		p.i++
		return true
	}
	for {
		if c, ok = p.peek(); !ok || c != '"' {
			return false
		}
		key, ok := p.str(true)
		if !ok {
			return false
		}
		if c, ok = p.peek(); !ok || c != ':' {
			return false
		}
		p.i++
		if !member(key) {
			return false
		}
		if c, ok = p.peek(); !ok {
			return false
		}
		switch c {
		case ',':
			p.i++
		case '}':
			p.i++
			return true
		default:
			return false
		}
	}
}

// array reads an array whose elements are ignored.
func (p *v153Scanner) array() bool {
	p.i++
	c, ok := p.peek()
	if !ok {
		return false
	}
	if c == ']' {
		p.i++
		return true
	}
	for {
		if !p.ignore() {
			return false
		}
		if c, ok = p.peek(); !ok {
			return false
		}
		switch c {
		case ',':
			p.i++
		case ']':
			p.i++
			return true
		default:
			return false
		}
	}
}

// any reads a value as serde_json's deserialize_any does for a visitor
// that only notes what kind of value it was: scalars in full, containers
// with their members ignored (map keys still parsed in full). text is the
// decoded string when the value was one.
func (p *v153Scanner) any() (kind int, text string, nonZero bool, ok bool) {
	c, more := p.peek()
	if !more {
		return 0, "", false, false
	}
	switch {
	case c == 'n':
		return v153Null, "", false, p.ident("null")
	case c == 't':
		return v153Other, "", true, p.ident("true")
	case c == 'f':
		return v153Other, "", false, p.ident("false")
	case c == '-' || ('0' <= c && c <= '9'):
		nonZero, ok = p.number(true)
		return v153Other, "", nonZero, ok
	case c == '"':
		text, ok = p.str(true)
		return v153Text, text, true, ok
	case c == '[':
		return v153Other, "", true, p.array()
	case c == '{':
		return v153Other, "", true, p.object(func(string) bool { return p.ignore() })
	}
	return 0, "", false, false
}

// optionalString is the visitor of an optional string field.
func (p *v153Scanner) optionalString() (v153OptionalString, bool) {
	kind, text, _, ok := p.any()
	return v153OptionalString{kind: kind, text: text}, ok
}

// callStatus reads the `call` value: an object's first `status`, read as
// an optional string, or null for anything else.
func (p *v153Scanner) callStatus() (v153OptionalString, bool) {
	if c, ok := p.peek(); ok && c == '{' {
		status, found := v153OptionalString{}, false
		ok := p.object(func(key string) bool {
			if key == "status" && !found {
				found = true
				var ok bool
				status, ok = p.optionalString()
				return ok
			}
			return p.ignore()
		})
		return status, ok
	}
	_, _, _, ok := p.any()
	return v153OptionalString{}, ok
}

// extractV153TranscriptMetadata is the single-pass extractor for revision
// 153's transcript metadata.
//
// Matches the original SQL (`json_valid` + `json_extract` for `$.kind`,
// `$.streaming`, and `$.call.status`) while validating and parsing each row
// once without allocating large payloads (`rawOutput`, `chunks`,
// `terminal_outputs`).
func extractV153TranscriptMetadata(bodyJSON string) (string, bool) {
	p := &v153Scanner{s: bodyJSON}
	var kind *string
	var streaming *bool
	var callStatus *v153OptionalString
	var ok bool
	if c, more := p.peek(); more && c == '{' {
		ok = p.object(func(key string) bool {
			switch {
			case key == "kind" && kind == nil:
				value, ok := p.optionalString()
				text := ""
				if value.kind == v153Text {
					text = value.text
				}
				kind = &text
				return ok
			case key == "streaming" && streaming == nil:
				_, _, nonZero, ok := p.any()
				streaming = &nonZero
				return ok
			case key == "call" && callStatus == nil:
				value, ok := p.callStatus()
				callStatus = &value
				return ok
			}
			return p.ignore()
		})
	} else {
		_, _, _, ok = p.any()
	}
	if ok {
		p.whitespace()
		ok = p.i == len(p.s)
	}
	if !ok {
		return "", true
	}
	meta := struct {
		kind       string
		streaming  bool
		callStatus v153OptionalString
	}{}
	if kind != nil {
		meta.kind = *kind
	}
	if streaming != nil {
		meta.streaming = *streaming
	}
	if callStatus != nil {
		meta.callStatus = *callStatus
	}
	settled := true
	switch meta.kind {
	case "agent", "thought":
		settled = !meta.streaming
	case "tool":
		switch meta.callStatus.kind {
		case v153Null:
			settled = false
		case v153Text:
			settled = meta.callStatus.text != "pending" && meta.callStatus.text != "in_progress"
		case v153Other:
			settled = true
		}
	}
	return meta.kind, settled
}

// migrateTranscriptMetadataV153 is revision 153: add spilled-detail pointers
// and indexed transcript metadata.
//
// Extracts `item_kind` and `settled` in a single pass per row instead of
// running SQLite's `json_valid`/`json_extract` 5–6 times per row over
// multi-MB tool payloads.
func migrateTranscriptMetadataV153(connection *Connection) error {
	const batchRows = 512
	started := time.Now()
	transaction, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	if _, err := transaction.Exec(`ALTER TABLE materialized_transcript_items ADD COLUMN detail_offset INTEGER;
         ALTER TABLE materialized_transcript_items ADD COLUMN detail_len INTEGER;
         ALTER TABLE materialized_transcript_items ADD COLUMN item_kind TEXT NOT NULL DEFAULT '';
         ALTER TABLE materialized_transcript_items ADD COLUMN settled INTEGER NOT NULL DEFAULT 1;
         ALTER TABLE materialized_transcript_items ADD COLUMN update_ordinal INTEGER NOT NULL DEFAULT 0;`); err != nil {
		return err
	}
	var updatedRows uint64
	if err := func() error {
		selectRows, err := transaction.Prepare(`SELECT rowid, COALESCE(latest_content_event_ordinal, position), body_json
             FROM materialized_transcript_items
             WHERE rowid > ?1
             ORDER BY rowid
             LIMIT ?2`)
		if err != nil {
			return err
		}
		defer selectRows.Close()
		update, err := transaction.Prepare(`UPDATE materialized_transcript_items
             SET item_kind = ?1, settled = ?2, update_ordinal = ?3
             WHERE rowid = ?4`)
		if err != nil {
			return err
		}
		defer update.Close()
		type metadata struct {
			rowid, updateOrdinal int64
			itemKind             string
			settled              bool
		}
		var lastRowid int64
		batch := make([]metadata, 0, batchRows)
		for {
			batch = batch[:0]
			rows, err := selectRows.Query(lastRowid, batchRows)
			if err != nil {
				return err
			}
			for rows.Next() {
				var row metadata
				var body sql.RawBytes
				if err := rows.Scan(&row.rowid, &row.updateOrdinal, &body); err != nil {
					rows.Close()
					return err
				}
				// rusqlite's ValueRef::as_str: the body must be UTF-8 text.
				if !utf8.Valid(body) {
					rows.Close()
					return errors.New("invalid UTF-8 in materialized_transcript_items.body_json")
				}
				row.itemKind, row.settled = extractV153TranscriptMetadata(string(body))
				batch = append(batch, row)
				lastRowid = row.rowid
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			if len(batch) == 0 {
				return nil
			}
			for _, row := range batch {
				if _, err := update.Exec(row.itemKind, row.settled, row.updateOrdinal, row.rowid); err != nil {
					return err
				}
			}
			updatedRows += uint64(len(batch))
		}
	}(); err != nil {
		return err
	}
	if _, err := transaction.Exec(`CREATE INDEX materialized_transcript_update_ordinal
             ON materialized_transcript_items (session_id, update_ordinal, position, stable_id);
         CREATE INDEX materialized_transcript_unsettled
             ON materialized_transcript_items (session_id, position, stable_id) WHERE settled = 0;
         UPDATE schema_compatibility
             SET minimum_compatible_version = 153 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at)
             VALUES (153, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version=153;`); err != nil {
		return err
	}
	if err := transaction.Commit(); err != nil {
		return err
	}
	if updatedRows > 0 {
		slog.Info("backfilled transcript metadata for schema 153",
			"rows", updatedRows,
			"elapsed_ms", uint64(time.Since(started).Milliseconds()))
	}
	return nil
}

// migrateSchema migrates the store. sessionsRoot is the managed archive
// directory derived from the path the store was opened with; nil for
// databases with no data directory.
func migrateSchema(connection *Connection, sessionsRoot *string) error {
	state, err := readSchemaState(connection)
	if err != nil {
		return err
	}
	version := state.revision
	if version > schemaVersion {
		return state.ensureSupported()
	}
	started := time.Now()
	var tuning *migrationTuningGuard
	if version < schemaVersion {
		if tuning, err = enterMigrationTuning(connection); err != nil {
			return err
		}
		defer tuning.release()
	}
	if version == 0 {
		// A fresh store is already at every revision its baseline contains;
		// only migrations newer than the baseline apply to it.
		if version, err = createBaselineSchema(connection); err != nil {
			return err
		}
	} else if version < legacyBaselineSchemaVersion {
		if err := migrateToBaseline(connection); err != nil {
			return fmt.Errorf("upgrade historical database schema: %w", err)
		}
		version = legacyBaselineSchemaVersion
	}
	// Compatible: adds one table. Older readers ignore it and treat read-write
	// mounts as copy-on-write, a behaviour difference rather than lost data.
	// Older writers rewrite `session_mounts` but never touch this table, so its
	// rows survive their updates; a row only applies while a mount with the same
	// source and destination is still not read-only, so an older build that
	// makes the mount read-only or removes it keeps that choice. The
	// compatibility floor stays where it is.
	if version < 34 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS session_mount_access (
                 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 source BLOB NOT NULL,
                 destination BLOB NOT NULL,
                 access TEXT NOT NULL CHECK(access IN ('rw')),
                 PRIMARY KEY(session_id, destination)
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (34, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 34;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds one nullable column. Older readers ignore it, and the
	// older writer's session upsert lists columns explicitly, so it preserves
	// the value. An older executable launching such a session uses the shared
	// `/workspace` instead of the recorded per-session path, which is a
	// behaviour difference, not data loss. The compatibility floor stays where
	// it is.
	if version < 35 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN container_workspace TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (35, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 35;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds one nullable column. Older readers ignore it, and the
	// older writer's session upsert lists columns explicitly, so it preserves
	// the value. An older executable launching such a session runs it without
	// the mbx build cache, which is a behaviour difference, not data loss. The
	// compatibility floor stays where it is.
	if version < 36 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN build_cache_json TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (36, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 36;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds one nullable column to `session_targets`. Only a
	// container sub-agent child row ever carries a value, and older builds
	// could never start such a child, so an older update that rewrites the row
	// without the column loses nothing usable. Older readers ignore it. The
	// compatibility floor stays where it is.
	if version < 37 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_targets ADD COLUMN borrowed_from TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (37, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 37;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds one table holding the dashboard's conversation pane
	// arrangement per workspace. Older readers never select from it and older
	// writers never touch it, so their updates leave its rows intact; a
	// workspace deleted by an older build still removes them through the
	// foreign key. Losing the table only means the conversation area opens as
	// a single pane. The compatibility floor stays where it is.
	if version < 38 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS workspace_layouts (
                 workspace_id TEXT PRIMARY KEY REFERENCES workspaces(workspace_id) ON DELETE CASCADE,
                 layout TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (38, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 38;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: persisted input_required API events can now omit the structured
	// request. Older readers require it and fail to deserialize the event log;
	// the shared read/write compatibility floor must advance with the revision.
	if version < 39 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 39 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (39, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 39;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: native child projections and relay observations must be preserved
	// by every reader/writer; older builds cannot interpret their lifecycle.
	if version < 40 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE native_agents (
                 owner TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 child TEXT NOT NULL,
                 staging INTEGER NOT NULL CHECK(staging IN (0,1)),
                 body TEXT NOT NULL CHECK(json_valid(body)),
                 PRIMARY KEY(owner, child, staging)
             ) STRICT;
             CREATE TABLE native_agent_transcript (
                 owner TEXT NOT NULL,
                 child TEXT NOT NULL,
                 staging INTEGER NOT NULL,
                 stable_id TEXT NOT NULL,
                 position INTEGER NOT NULL,
                 body TEXT NOT NULL CHECK(json_valid(body)),
                 PRIMARY KEY(owner, child, staging, stable_id),
                 FOREIGN KEY(owner, child, staging) REFERENCES native_agents(owner, child, staging)
                     ON DELETE CASCADE ON UPDATE CASCADE
             ) STRICT;
             CREATE INDEX native_agent_transcript_position ON native_agent_transcript(owner, child, staging, position);
             CREATE TABLE native_agent_replay (
                 owner TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE
             ) STRICT;
             UPDATE schema_compatibility SET minimum_compatible_version = 40 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (40, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 40;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: clear-context relay commands/outcomes are persisted in event
	// JSON. Older readers cannot decode them or honor the context boundary.
	if version < 41 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 41 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (41, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 41;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older layout writers discard Browse identity and pin badges.
	if version < 42 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 42 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (42, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 42;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: durable steering commands/observations and native availability
	// cannot be interpreted or preserved by older readers and writers.
	if version < 43 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = 43 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (43, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 43;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: new quota recovery commands in stored relay JSON cannot be
	// read or preserved by older binaries, even though the cache is additive.
	if version < 44 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE quota_reset_cache (identity TEXT PRIMARY KEY, body TEXT NOT NULL);
            UPDATE schema_compatibility SET minimum_compatible_version = 44 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (44, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 44;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds one nullable column. Older readers ignore it, and the
	// older writer's session upsert lists columns explicitly, so it preserves
	// the value. An older executable relaunching such a session starts it at
	// HEAD or the remote default branch instead of the recorded revision,
	// which is a behaviour difference, not data loss. The compatibility floor
	// stays where it is.
	if version < 45 {
		// The column is added only when it is absent, the way migration 34
		// creates its table only when absent: a store rolled back to an older
		// revision still carries the column, and a second ALTER would refuse.
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "launch_base"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN launch_base TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (45, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 45;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older writers can replace a target without updating its saved
	// connection, leaving access metadata attached to the wrong resource.
	// Refuse both older readers and writers before they operate that target.
	if version < 46 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "target_runtime_json"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN target_runtime_json TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE schema_compatibility SET minimum_compatible_version = 46 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (46, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 46;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: the managed checkout JSON can now describe an independent
	// clone. Older readers reject its `kind`, and older writers cannot safely
	// retain that clone's unpublished commits during lifecycle cleanup.
	if version < 47 {
		addBranch := ""
		if has, err := tableHasColumn(connection, "sessions", "launch_branch"); err != nil {
			return err
		} else if !has {
			addBranch = `ALTER TABLE sessions ADD COLUMN launch_branch TEXT;`
		}
		addPublication := ""
		if has, err := tableHasColumn(connection, "sessions", "publication_json"); err != nil {
			return err
		} else if !has {
			addPublication = `ALTER TABLE sessions ADD COLUMN publication_json TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addBranch + `
             ` + addPublication + `
             UPDATE schema_compatibility SET minimum_compatible_version = 47 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (47, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 47;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: stored relay JSON can now hold the steering-returned outcome,
	// and stored active-turn JSON the prompt a steer continued, which older
	// readers reject and older writers would drop.
	if version < 48 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 48 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (48, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 48;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: a sub-agent record can now say its child has the `handback`
	// tool, and older readers refuse the unknown field. The reports themselves
	// live in their own table, because a full state save rewrites every
	// sub-agent record from whatever copy the saving controller holds.
	if version < 49 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS subagent_handbacks (
                 child_session_id TEXT PRIMARY KEY,
                 handback_command_id TEXT,
                 handback_message TEXT,
                 handback_recorded_at_ms INTEGER,
                 reminder_command_id TEXT,
                 reminder_for_command_id TEXT,
                 reminder_sent_at_ms INTEGER,
                 reminder_failed_for_command_id TEXT
             );
             UPDATE schema_compatibility SET minimum_compatible_version = 49 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (49, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 49;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: a new nullable column that only this build reads. Older
	// readers ignore it, and older writers name their columns, so an update
	// from one keeps it.
	if version < 50 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "subagent_handbacks", "awaited_ordinal"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE subagent_handbacks ADD COLUMN awaited_ordinal INTEGER;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (50, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 50;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: the directory on the parent's target where a child writes
	// the details its report points to. A nullable column only this build
	// reads, like `awaited_ordinal`.
	if version < 51 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "subagent_handbacks", "report_dir"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE subagent_handbacks ADD COLUMN report_dir TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (51, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 51;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds one table that only this build reads. It lists the
	// sub-agents a parent's suspend stopped until the parent's model has been
	// told. It is not a column of `sessions` because a full state save
	// rewrites every session row from whatever copy the saving controller
	// holds, which could drop the list or bring back one already delivered.
	// Rows go with their parent's session row.
	if version < 52 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS stopped_subagents (
                 parent_session_id TEXT NOT NULL
                     REFERENCES sessions(session_id) ON DELETE CASCADE,
                 child_session_id TEXT NOT NULL,
                 record_json TEXT NOT NULL CHECK(json_valid(record_json)),
                 PRIMARY KEY(parent_session_id, child_session_id)
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (52, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 52;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: a sub-agent whose turn ended can be stored as `parked`. The
	// `sessions.state` constraint has to be rebuilt to admit it, and an older
	// reader panics on a state it does not know, so the floor rises with the
	// revision.
	if version < 53 {
		if err := migrateParkedSessionState(connection); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot enforce exact checkout preparation on
	// admitted sessions, so they must not recover or provision these records.
	if version < 54 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "checkout_json"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN checkout_json TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE schema_compatibility SET minimum_compatible_version = 54 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (54, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 54;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot enforce the runtime constraint or read
	// the new runtime receipt stored in relay/API events.
	if version < 55 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "expected_runtime_identity"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN expected_runtime_identity TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE schema_compatibility SET minimum_compatible_version = 55 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (55, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 55;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers/writers cannot honor None or fixed model/effort.
	if version < 56 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "subagents"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN subagents TEXT CHECK(subagents IS NULL OR json_valid(subagents));`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE sessions SET subagents = CASE WHEN mjolnir_subagents = 1
                 THEN '{"mode":"all_models"}' ELSE '{"mode":"native"}' END WHERE subagents IS NULL AND mjolnir_subagents IS NOT NULL;
             CREATE TABLE IF NOT EXISTS subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
             UPDATE schema_compatibility SET minimum_compatible_version = 56 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (56, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 56;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: typed event bodies cannot be decoded by older readers, and
	// pending checkpoint identities must survive every writer's transitions.
	if version < 57 {
		if err := func() error {
			tx, err := connection.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`DROP TRIGGER IF EXISTS api_session_error_updated;
            DROP TRIGGER IF EXISTS api_session_error_inserted;
            CREATE TABLE IF NOT EXISTS checkpoint_operations (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                command_id TEXT NOT NULL UNIQUE,
                related_command_ids TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(related_command_ids))
            ) STRICT;`); err != nil {
				return err
			}
			if err := migrateEventOutcomes(tx); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 57 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (57, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 57;`); err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: relay assessment observations and seeded-context commands are
	// persisted as JSON that older readers cannot decode or preserve.
	if version < 58 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = 58 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (58, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 58;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: an older daemon cannot resume acknowledged startup delivery
	// and may instead restore or resend its prompt with a different identity.
	if version < 59 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE IF NOT EXISTS startup_steps (
                sequence INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id TEXT NOT NULL,
                group_id TEXT,
                command_id TEXT NOT NULL UNIQUE,
                step_json TEXT NOT NULL,
                phase TEXT NOT NULL DEFAULT 'pending'
                    CHECK (phase IN ('pending', 'delivering', 'accepted', 'cancelling', 'rejecting', 'done', 'failed', 'dismissed')),
                error TEXT,
                accepted_ordinal INTEGER
            ) STRICT;
            CREATE INDEX IF NOT EXISTS startup_steps_session_sequence
                ON startup_steps(session_id, sequence);
            CREATE INDEX IF NOT EXISTS startup_steps_group_sequence
                ON startup_steps(group_id, sequence) WHERE group_id IS NOT NULL;
            CREATE INDEX IF NOT EXISTS startup_steps_pending
                ON startup_steps(session_id, sequence)
                WHERE phase IN ('pending', 'delivering', 'accepted', 'cancelling', 'rejecting');
            UPDATE schema_compatibility SET minimum_compatible_version = 59 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (59, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 59;
            COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: older dispatchers would resolve a prepared request's target
	// again instead of honoring its persisted effect identity and outcome.
	if version < 60 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE IF NOT EXISTS delegation_effects (
                parent_session_id TEXT NOT NULL,
                request_id TEXT NOT NULL,
                phase TEXT NOT NULL,
                prepared_json TEXT,
                result_json TEXT,
                receipt_pending INTEGER NOT NULL DEFAULT 0,
                PRIMARY KEY(parent_session_id, request_id)
            ) STRICT;
            CREATE INDEX IF NOT EXISTS delegation_effects_receipt_cleanup
                ON delegation_effects(parent_session_id, request_id) WHERE receipt_pending = 1;
            UPDATE schema_compatibility SET minimum_compatible_version = 60 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (60, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 60;
            COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: older review hosts clear active reviews on startup and cannot
	// reconstruct or preserve the durable orchestration and effect outbox.
	if version < 61 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "turn_review_state", "orchestration"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE turn_review_state ADD COLUMN orchestration TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            ` + addColumn + `
            UPDATE schema_compatibility SET minimum_compatible_version = 61 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (61, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 61;
            COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: older recovery cannot distinguish an accepted worker swap
	// awaiting readiness from a worker that should be recreated or abandoned.
	if version < 62 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE IF NOT EXISTS worker_restart_intents (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                operation_id TEXT NOT NULL,
                target_json TEXT NOT NULL,
                desired_build TEXT NOT NULL,
                phase TEXT NOT NULL CHECK(phase IN ('prepared', 'swapping', 'awaiting_readiness'))
            ) STRICT;
            UPDATE schema_compatibility SET minimum_compatible_version = 62 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (62, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 62;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older delegation executors do not fence delayed lifecycle
	// effects against the durable incarnation they originally selected.
	if version < 63 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE IF NOT EXISTS session_incarnations (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                identity TEXT NOT NULL
            ) STRICT;
            INSERT OR IGNORE INTO session_incarnations(session_id, identity)
                SELECT session_id, lower(hex(randomblob(16))) FROM sessions;
            CREATE TRIGGER IF NOT EXISTS session_incarnation_insert
                AFTER INSERT ON sessions BEGIN
                    INSERT INTO session_incarnations(session_id, identity)
                    VALUES(NEW.session_id, lower(hex(randomblob(16))));
                END;
            CREATE TRIGGER IF NOT EXISTS session_incarnation_resume
                AFTER UPDATE OF state ON sessions
                WHEN (NEW.state = 'provisioning' AND OLD.state <> 'provisioning')
                  OR (NEW.state = 'running' AND OLD.state IN
                      ('stopped', 'parked', 'error', 'lost', 'destroyed-with-data-loss'))
                BEGIN
                    UPDATE session_incarnations SET identity = lower(hex(randomblob(16)))
                    WHERE session_id = NEW.session_id;
                END;
            UPDATE schema_compatibility SET minimum_compatible_version = 63 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (63, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 63;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: Move-only handoffs do not contain workspace backups. Older
	// daemons can mistake a retained source for a target safe to destroy.
	if version < 64 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE TABLE IF NOT EXISTS retained_move_sources (
                operation_id TEXT PRIMARY KEY,
                session_id TEXT NOT NULL,
                source_json TEXT NOT NULL,
                exclusions_json TEXT NOT NULL,
                created_at TEXT NOT NULL
            ) STRICT;
            UPDATE schema_compatibility SET minimum_compatible_version = 64 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (64, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 64;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: removes the durable review orchestration and the execution
	// incarnation fence that migrations 61 and 63 introduced. Reviews running
	// when the daemon stops are cancelled and re-covered by the next review,
	// and a sub-agent close is admitted once per request instead of being
	// fenced against a resumed child. An older daemon would still write both.
	if version < 65 {
		dropColumn := ""
		if has, err := tableHasColumn(connection, "turn_review_state", "orchestration"); err != nil {
			return err
		} else if has {
			dropColumn = `ALTER TABLE turn_review_state DROP COLUMN orchestration;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            DROP TRIGGER IF EXISTS session_incarnation_insert;
            DROP TRIGGER IF EXISTS session_incarnation_resume;
            DROP TABLE IF EXISTS session_incarnations;
            ` + dropColumn + `
            UPDATE schema_compatibility SET minimum_compatible_version = 65 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (65, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 65;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: removes the saved runtime constraint; older daemons still
	// read and write it. Historical receipts remain readable in event history.
	if version < 66 {
		dropColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "expected_runtime_identity"); err != nil {
			return err
		} else if has {
			dropColumn = `ALTER TABLE sessions DROP COLUMN expected_runtime_identity;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            ` + dropColumn + `
            UPDATE schema_compatibility SET minimum_compatible_version = 66 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (66, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 66;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: accounting is owned by durable session identities. Older
	// projection writers cannot capture selections or preserve tree identity.
	if version < 67 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            ` + accountingMigrationSQL + `
            UPDATE schema_compatibility SET minimum_compatible_version = 67 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (67, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 67;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode or resume startup teardown, and
	// would release capacity or provision over a surviving failed worker.
	if version < 68 {
		if err := migrateStartupCleanupState(connection); err != nil {
			return err
		}
	}

	// Breaking: revision 67 existed in two branches (accounting or projects).
	// Reconcile both histories; neither older writer can preserve the union.
	if version < 69 {
		hasAccounting, err := schemaRowExists(connection, `SELECT 1 FROM sqlite_schema WHERE type='table' AND name='subagent_accounting'`)
		if err != nil {
			return err
		}
		accounting := accountingMigrationSQL
		if hasAccounting {
			accounting = ""
		}
		addSnapshot := ""
		if has, err := tableHasColumn(connection, "sessions", "project_json"); err != nil {
			return err
		} else if !has {
			addSnapshot = `ALTER TABLE sessions ADD COLUMN project_json TEXT CHECK(project_json IS NULL OR json_valid(project_json));`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            ` + accounting + `
            ` + addSnapshot + `
            CREATE TABLE IF NOT EXISTS project_catalog (
                bundle_id TEXT PRIMARY KEY,
                project_key TEXT NOT NULL UNIQUE,
                snapshot_json TEXT NOT NULL CHECK(json_valid(snapshot_json)),
                hidden INTEGER NOT NULL DEFAULT 0 CHECK(hidden IN (0,1))
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_aliases (
                bundle_id TEXT PRIMARY KEY,
                canonical_id TEXT NOT NULL REFERENCES project_catalog(bundle_id),
                snapshot_json TEXT NOT NULL CHECK(json_valid(snapshot_json)),
                config_pending INTEGER NOT NULL DEFAULT 0 CHECK(config_pending IN (0,1))
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_session_aliases (
                session_id TEXT NOT NULL REFERENCES session_contexts(session_id) ON DELETE CASCADE,
                bundle_id TEXT NOT NULL, PRIMARY KEY(session_id,bundle_id)
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_locations (
                host TEXT NOT NULL,
                directory BLOB NOT NULL,
                checkout_root BLOB NOT NULL,
                repository_root BLOB NOT NULL,
                identity_json TEXT NOT NULL CHECK(json_valid(identity_json)),
                seen_at TEXT NOT NULL,
                PRIMARY KEY(host, directory)
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_seed_homes (
                harness TEXT NOT NULL,
                home BLOB NOT NULL,
                PRIMARY KEY(harness, home)
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_seed_failures (
             harness TEXT NOT NULL, home BLOB NOT NULL, directory BLOB NOT NULL, error TEXT NOT NULL, source_file INTEGER NOT NULL CHECK(source_file IN (0,1)),
             PRIMARY KEY(harness,home,directory)
         ) STRICT;
         CREATE TABLE IF NOT EXISTS project_discovery_changes (
                sequence INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id TEXT NOT NULL,
                directory BLOB,
                managed_worktree TEXT,
                target_template_id TEXT NOT NULL
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_discovery_progress (
                singleton INTEGER PRIMARY KEY CHECK(singleton=1),
                sequence INTEGER NOT NULL DEFAULT 0
            ) STRICT;
            CREATE TABLE IF NOT EXISTS project_discovery_failures (
                sequence INTEGER PRIMARY KEY REFERENCES project_discovery_changes(sequence) ON DELETE CASCADE,
                error TEXT NOT NULL
            ) STRICT;
            INSERT OR IGNORE INTO project_discovery_progress(singleton) VALUES(1);
            INSERT INTO project_discovery_changes(session_id, directory, managed_worktree, target_template_id)
                SELECT session_id, project_directory, managed_worktree, target_template_id FROM sessions
                WHERE project_directory IS NOT NULL AND NOT EXISTS (
                    SELECT 1 FROM project_discovery_changes d WHERE d.session_id=sessions.session_id
                );
            CREATE TRIGGER IF NOT EXISTS project_discovery_insert AFTER INSERT ON sessions
                WHEN NEW.project_directory IS NOT NULL BEGIN
                    INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                    VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                END;
            CREATE TRIGGER IF NOT EXISTS project_discovery_update AFTER UPDATE OF project_directory,managed_worktree,target_template_id ON sessions
                WHEN NEW.project_directory IS NOT NULL AND
                    (NEW.project_directory IS NOT OLD.project_directory
                    OR NEW.managed_worktree IS NOT OLD.managed_worktree
                    OR NEW.target_template_id IS NOT OLD.target_template_id) BEGIN
                    INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                    VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                END;
            UPDATE schema_compatibility SET minimum_compatible_version=69 WHERE singleton=1;
            INSERT INTO schema_migrations(version,applied_at) VALUES(69,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
            PRAGMA user_version=69;
            COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: only shortens existing title text. Older readers and writers
	// accept the same column and values; no schema or JSON shape changes.
	if version < 70 {
		if err := func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			rows, err := transaction.Query(`SELECT session_id, acp_session_title FROM sessions WHERE length(acp_session_title) > ?1`, core.MaxSessionTitleChars)
			if err != nil {
				return err
			}
			type title struct{ sessionID, title string }
			var titles []title
			for rows.Next() {
				var row title
				if err := rows.Scan(&row.sessionID, &row.title); err != nil {
					rows.Close()
					return err
				}
				titles = append(titles, row)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for _, row := range titles {
				var normalized any
				if text, ok := core.NormalizeSessionTitle(row.title); ok {
					normalized = text
				}
				if _, err := transaction.Exec(`UPDATE sessions SET acp_session_title = ?2 WHERE session_id = ?1`, row.sessionID, normalized); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (70, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 70;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older strict Move JSON readers discard prepared EC2 ownership.
	if version < 71 {
		if err := func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version=71 WHERE singleton=1;
             INSERT INTO schema_migrations(version,applied_at)
                 VALUES(71,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version=71;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: adds one nullable column. Older readers ignore it, and the
	// older writer's session upsert lists columns explicitly, so it preserves
	// the value. An older executable reviews such a session by `[review]`
	// alone, which is a behaviour difference, not data loss. The
	// compatibility floor stays where it is.
	if version < 72 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "review_json"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN review_json TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (72, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 72;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds a table for accepted session restarts. Older builds do
	// not query or rewrite it, and session updates leave its rows intact. A
	// restart row is removed only by the newer daemon after completion or an
	// explicit cancellation, so the compatibility floor stays where it is.
	if version < 73 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS session_restart_intents (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL,
                 phase TEXT NOT NULL CHECK(phase IN ('stopping', 'restoring_in_place', 'fallback')),
                 updated_at TEXT NOT NULL,
                 checkpoint_sha256 TEXT,
                 checkpoint_started INTEGER NOT NULL DEFAULT 0 CHECK(checkpoint_started IN (0, 1))
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (73, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 73;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons do not know the `opencode` harness. They skip
	// such a session when loading state, and the next full state save deletes
	// it, so the compatibility floor rises with the new harness kind.
	if version < 74 {
		if err := migrateOpencodeHarnessKind(connection); err != nil {
			return err
		}
	}

	// Compatible: adds only mailbox/GitHub tables. Older daemons do not read
	// or rewrite them, and these tables deliberately have no session foreign
	// keys so older session-table maintenance cannot cascade away queued data.
	// The current daemon prunes rows after it observes a destroyed session.
	if version < 75 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS github_watch_cursors (
                 owner TEXT NOT NULL,
                 repo TEXT NOT NULL,
                 items_watermark_at TEXT,
                 items_watermark_id INTEGER,
                 items_etag TEXT,
                 comments_cursor TEXT,
                 PRIMARY KEY(owner, repo)
             ) STRICT;
             CREATE TABLE IF NOT EXISTS github_watch_classifications (
                 owner TEXT NOT NULL,
                 repo TEXT NOT NULL,
                 number INTEGER NOT NULL,
                 session_id TEXT NOT NULL,
                 kind TEXT NOT NULL CHECK(kind IN ('issue', 'pull_request')),
                 title TEXT NOT NULL,
                 url TEXT NOT NULL,
                 created_at TEXT NOT NULL,
                 interested INTEGER NOT NULL CHECK(interested IN (0, 1)),
                 created INTEGER NOT NULL CHECK(created IN (0, 1)),
                 PRIMARY KEY(owner, repo, number, session_id)
             ) STRICT;
             CREATE TABLE IF NOT EXISTS github_watch_items (
                 owner TEXT NOT NULL,
                 repo TEXT NOT NULL,
                 number INTEGER NOT NULL,
                 creator_session_id TEXT NOT NULL,
                 kind TEXT NOT NULL CHECK(kind IN ('issue', 'pull_request')),
                 title TEXT NOT NULL,
                 url TEXT NOT NULL,
                 created_at TEXT NOT NULL,
                 pull_request_etag TEXT,
                 pull_request_state TEXT CHECK(pull_request_state IS NULL OR pull_request_state IN ('open', 'closed')),
                 PRIMARY KEY(owner, repo, number)
             ) STRICT;
             CREATE TABLE IF NOT EXISTS mailbox_outbox (
                 event_key TEXT PRIMARY KEY,
                 target_session_id TEXT NOT NULL,
                 event_json TEXT NOT NULL,
                 wake INTEGER NOT NULL CHECK(wake IN (0, 1)),
                 unpark INTEGER NOT NULL DEFAULT 0 CHECK(unpark IN (0, 1)),
                 created_at TEXT NOT NULL,
                 accepted_at TEXT,
                 accepted_command_id TEXT,
                 accepted_ordinal INTEGER
             ) STRICT;
             CREATE INDEX IF NOT EXISTS mailbox_outbox_pending
                 ON mailbox_outbox(accepted_at, created_at);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (75, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 75;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds a nullable mailbox failure column. Protocol-75 readers
	// ignore it, and the accepted_at marker keeps them from retrying a row
	// already failed by a newer daemon; their explicit-column updates preserve
	// the failure value. The compatibility floor stays at 74.
	if version < 76 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "mailbox_outbox", "failure"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE mailbox_outbox ADD COLUMN failure TEXT;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (76, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 76;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: abandoned composer prompts have no relay event ordinal.
	// Older readers select the history id, session, and text without decoding
	// this column; older writers continue inserting non-null ordinals. The
	// uniqueness constraint and existing rows are preserved, and NULL ordinals
	// remain distinct under SQLite's UNIQUE semantics.
	if version < 77 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE prompt_history_nullable_v77 (
                 history_id INTEGER PRIMARY KEY,
                 session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                 event_ordinal INTEGER CHECK(event_ordinal IS NULL OR event_ordinal >= 0),
                 submitted_at TEXT NOT NULL,
                 text TEXT NOT NULL CHECK(length(trim(text)) > 0),
                 UNIQUE(session_id, event_ordinal)
             ) STRICT;
             INSERT INTO prompt_history_nullable_v77
                 SELECT history_id, session_id, event_ordinal, submitted_at, text
                 FROM prompt_history;
             DROP TABLE prompt_history;
             ALTER TABLE prompt_history_nullable_v77 RENAME TO prompt_history;
             CREATE INDEX prompt_history_session_recent
                 ON prompt_history(session_id, history_id DESC);
             CREATE INDEX prompt_history_recent
                 ON prompt_history(history_id DESC);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (77, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 77;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers cannot decode the typed `message` transcript
	// body. Preserve all history and advance both read/write compatibility.
	if version < 78 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 78 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (78, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 78;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: runtime JSON now records native cache placement. Older writers
	// discard that field, losing the authoritative path of fixed container
	// mounts during lifecycle transitions. No existing placement is changed.
	if version < 79 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 79 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (79, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 79;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds two columns with defaults, the per-session opt-outs
	// from project memory and from the agent mailbox. Older readers ignore
	// them, and the older writer's session upsert lists columns explicitly, so
	// it preserves the values. An older executable would start such a session
	// with the workspace's project memory and the mailbox, which is a
	// behaviour difference after a manual downgrade, not data loss. The
	// compatibility floor stays where it is.
	if version < 80 {
		addColumn := func(column string) (string, error) {
			has, err := tableHasColumn(connection, "sessions", column)
			if err != nil || has {
				return "", err
			}
			return `ALTER TABLE sessions ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0;`, nil
		}
		projectMemory, err := addColumn("no_project_memory")
		if err != nil {
			return err
		}
		mailbox, err := addColumn("no_mailbox")
		if err != nil {
			return err
		}
		addColumns := projectMemory + mailbox
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumns + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (80, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 80;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers cannot decode the new mjolnir policy or task_type
	// spawn actions; older writers can discard those durable routing choices.
	if version < 81 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 81 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (81, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 81;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers reject semantic turn kinds, and older writers
	// discard the exact raw outcome retained beside the semantic projection.
	if version < 82 {
		if err := migrateTurnOutcomeSchema(connection); err != nil {
			return err
		}
	}

	// Breaking: older daemons reject the recreation phase and discard applied
	// container settings from target_runtime_json when saving a session.
	if version < 83 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_restart_intents RENAME TO session_restart_intents_v82;
             CREATE TABLE session_restart_intents (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL,
                 phase TEXT NOT NULL CHECK(phase IN ('stopping', 'restoring_in_place', 'recreating_container', 'cancel_requested', 'fallback')),
                 updated_at TEXT NOT NULL,
                 checkpoint_sha256 TEXT,
                 checkpoint_started INTEGER NOT NULL DEFAULT 0 CHECK(checkpoint_started IN (0, 1)),
                 container_recreation_acknowledged INTEGER NOT NULL DEFAULT 0 CHECK(container_recreation_acknowledged IN (0, 1))
             ) STRICT;
             INSERT INTO session_restart_intents(session_id, operation_id, phase, updated_at, checkpoint_sha256, checkpoint_started)
                 SELECT session_id, operation_id, phase, updated_at, checkpoint_sha256, checkpoint_started
                 FROM session_restart_intents_v82;
             DROP TABLE session_restart_intents_v82;
             UPDATE schema_compatibility SET minimum_compatible_version = 83 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (83, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 83;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Keep notification_epoch for schema-84 compatibility; new notifications do not use it.
	// Breaking: older daemons cannot decode persisted AwaitChildren requests
	// and discard the worker-owned child-wait intent from continuation state.
	if version < 84 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE subagent_sessions ADD COLUMN notification_epoch INTEGER NOT NULL DEFAULT 0 CHECK(notification_epoch >= 0);
             UPDATE schema_compatibility SET minimum_compatible_version = 84 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (84, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 84;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons address the removed feed and PR-state columns.
	// Reset progress atomically so existing watches deliver only new activity.
	if version < 85 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE github_watch_cursors RENAME TO github_watch_cursors_v84;
             CREATE TABLE github_watch_cursors (
                 owner TEXT NOT NULL, repo TEXT NOT NULL,
                 updated_at TEXT NOT NULL, watch_started_at TEXT NOT NULL,
                 reconciled_through TEXT NOT NULL,
                 last_reconciled_at_ms INTEGER,
                 PRIMARY KEY(owner, repo)
             ) STRICT;
             INSERT INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
                 SELECT owner, repo, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
                 FROM github_watch_cursors_v84;
             INSERT OR IGNORE INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
                 SELECT DISTINCT owner, repo, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
                 FROM github_watch_items;
             DROP TABLE github_watch_cursors_v84;
             ALTER TABLE github_watch_items DROP COLUMN pull_request_etag;
             ALTER TABLE github_watch_items DROP COLUMN pull_request_state;
             ALTER TABLE github_watch_items ADD COLUMN timeline_at TEXT NOT NULL DEFAULT '';
             ALTER TABLE github_watch_items ADD COLUMN timeline_id INTEGER NOT NULL DEFAULT 0;
             ALTER TABLE github_watch_items ADD COLUMN review_comments_at TEXT NOT NULL DEFAULT '';
             ALTER TABLE github_watch_items ADD COLUMN review_comments_id INTEGER NOT NULL DEFAULT 0;
             ALTER TABLE github_watch_items ADD COLUMN processed_at TEXT NOT NULL DEFAULT '';
             UPDATE github_watch_items SET timeline_at=(SELECT watch_started_at FROM github_watch_cursors c WHERE c.owner=github_watch_items.owner AND c.repo=github_watch_items.repo),
                 review_comments_at=(SELECT watch_started_at FROM github_watch_cursors c WHERE c.owner=github_watch_items.owner AND c.repo=github_watch_items.repo),
                 processed_at=(SELECT watch_started_at FROM github_watch_cursors c WHERE c.owner=github_watch_items.owner AND c.repo=github_watch_items.repo);
             CREATE TABLE github_seen_items (
                 owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL,
                 kind TEXT NOT NULL, title TEXT NOT NULL, url TEXT NOT NULL,
                 author TEXT NOT NULL, body TEXT NOT NULL,
                 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
                 PRIMARY KEY(owner, repo, number)
             ) STRICT;
             CREATE TABLE github_watch_classification_failures (
                 owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL,
                 session_id TEXT NOT NULL, attempts INTEGER NOT NULL CHECK(attempts > 0),
                 last_attempt_at_ms INTEGER NOT NULL, next_attempt_at_ms INTEGER NOT NULL,
                 PRIMARY KEY(owner, repo, number, session_id)
             ) STRICT;
             UPDATE schema_compatibility SET minimum_compatible_version=85 WHERE singleton=1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (85, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=85;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: older readers and writers leave this independent receipt
	// table intact; no existing JSON, enum, or update contract changes.
	if version < 86 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS mailbox_reset_frontiers (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 through_ordinal INTEGER NOT NULL CHECK(through_ordinal >= 0)
             ) STRICT;
             INSERT OR IGNORE INTO mailbox_reset_frontiers(session_id, through_ordinal)
                 SELECT session_id, applied_event_ordinal FROM materialized_sessions
                 WHERE session_id IN (SELECT session_id FROM sessions);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (86, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 86;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: stored elicitation requests can say they are tool permission
	// forms (`tool_permission`), and older readers refuse the unknown field.
	if version < 87 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 87 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (87, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 87;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: a container's applied settings in target_runtime_json now
	// record the default image it was created from, which decides whether an
	// upgrade recreates it. Older writers discard that field, and the
	// container would then never move to the upgraded image's worker.
	if version < 88 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 88 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (88, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 88;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: a Restart intent can now be automatic, the container
	// recreation an upgrade starts on its own. Such a Restart defers rather
	// than interrupting work; an older daemon would recover it as one a person
	// asked for and interrupt a running turn to finish it.
	if version < 89 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_restart_intents ADD COLUMN automatic INTEGER NOT NULL DEFAULT 0 CHECK(automatic IN (0, 1));
             UPDATE schema_compatibility SET minimum_compatible_version = 89 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (89, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 89;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons do not know the `mimo` harness. They skip such
	// sessions when loading state, and a full state save would delete them, so
	// the compatibility floor rises with the new harness kind. MiMo Code has
	// since been removed; the constraint keeps admitting `mimo` so rows an
	// earlier release wrote stay readable, and loading skips them.
	if version < 90 {
		if err := migrateMimoHarnessKind(connection); err != nil {
			return err
		}
	}

	// Breaking: older daemons interpret every restart as checkpoint-based
	// recreation and can delete storage retained by an explicit upgrade.
	if version < 91 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_restart_intents ADD COLUMN container_upgrade_json TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 91 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (91, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 91;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons do not know the `dsh` harness. They skip such
	// sessions when loading state, and a full state save would delete them, so
	// the compatibility floor rises with the new harness kind.
	if version < 92 {
		if err := admitHarnessKind(connection, "mimo", "dsh", 92); err != nil {
			return fmt.Errorf("migrate DSH harness constraints: %w", err)
		}
	}

	// Compatible: each turn's selection now records the profile that ran it,
	// so usage reports can filter by profile across sub-agent trees and after
	// a child is destroyed. Older daemons name their columns when recording a
	// selection and never read this one; turns they record leave it NULL,
	// which the report treats as an unknown profile. Existing rows take their
	// session's current profile, the only record that survives for them.
	if version < 93 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_turn_selections ADD COLUMN profile TEXT;
             UPDATE session_turn_selections SET profile = (
                 SELECT last_profile FROM sessions s
                 WHERE s.session_id = session_turn_selections.session_id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (93, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 93;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: the new frontier is projection bookkeeping. Older readers
	// ignore it and older named-column upserts preserve it; the read/write
	// floor stays at 92. Rebuilds must not publish old questions as new mail.
	if version < 94 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "materialized_sessions", "input_required_event_frontier"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE materialized_sessions ADD COLUMN input_required_event_frontier INTEGER NOT NULL DEFAULT 0 CHECK(input_required_event_frontier >= 0);`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE materialized_sessions SET input_required_event_frontier = max(input_required_event_frontier, applied_event_ordinal);
             INSERT INTO schema_migrations(version, applied_at) VALUES (94, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 94;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons still read and write the removed plan-review tables.
	if version < 95 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             DROP TABLE IF EXISTS second_opinion_reviews;
             DROP TABLE IF EXISTS second_opinion_defaults;
             UPDATE schema_compatibility SET minimum_compatible_version = 95 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (95, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 95;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers reject reviewer child records, and must never
	// deliver a reviewer's private verdict as an ordinary child report.
	if version < 96 {
		childState := ""
		if has, err := tableHasColumn(connection, "turn_review_state", "child_session_id"); err != nil {
			return err
		} else if !has {
			childState = `ALTER TABLE turn_review_state ADD COLUMN child_session_id TEXT;
             UPDATE subagent_sessions SET request_key = 'worker:' || request_key;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + childState + `
             UPDATE schema_compatibility SET minimum_compatible_version = 96 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (96, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 96;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode durable RequestReview delegation
	// actions or ReviewVerdict mailbox bodies. Refuse their reads and writes
	// before either new enum value can be stored.
	if version < 97 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 97 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (97, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 97;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: a session on a remote Apple container host records the new
	// `ssh-apple-container` target kind, and older readers treat an unknown
	// kind as impossible. Refuse their reads and writes before such a row can
	// be stored. The table is recreated because SQLite cannot widen a column
	// CHECK in place.
	if version < 98 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE session_targets RENAME TO session_targets_v97;
             CREATE TABLE session_targets (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 kind TEXT NOT NULL CHECK(kind IN ('local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container')),
                 host TEXT,
                 resource_id TEXT,
                 address TEXT,
                 workspace BLOB,
                 worker_id TEXT,
                 workspace_storage TEXT,
                 borrowed_from TEXT,
                 CHECK(
                     (kind = 'local-bare' AND workspace IS NOT NULL
                      AND host IS NULL AND resource_id IS NULL AND address IS NULL AND worker_id IS NULL)
                  OR (kind IN ('local-podman','local-docker','apple-container') AND resource_id IS NOT NULL
                      AND host IS NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                  OR (kind = 'aws-ec2' AND resource_id IS NOT NULL
                      AND host IS NULL AND workspace IS NULL AND worker_id IS NULL)
                  OR (kind = 'ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL
                      AND resource_id IS NULL AND address IS NULL)
                  OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container') AND host IS NOT NULL AND resource_id IS NOT NULL
                      AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                 )
             ) STRICT;
             INSERT INTO session_targets(session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from)
                 SELECT session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from
                 FROM session_targets_v97;
             DROP TABLE session_targets_v97;
             UPDATE schema_compatibility SET minimum_compatible_version = 98 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (98, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 98;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode OperatorAway/OperatorBack mailbox bodies.
	if version < 99 {
		addFrontier := ""
		if has, err := tableHasColumn(connection, "materialized_sessions", "operator_away_event_frontier"); err != nil {
			return err
		} else if !has {
			addFrontier = `ALTER TABLE materialized_sessions ADD COLUMN operator_away_event_frontier INTEGER NOT NULL DEFAULT 0 CHECK(operator_away_event_frontier >= 0);`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS operator_away (singleton INTEGER PRIMARY KEY CHECK(singleton=1), away INTEGER NOT NULL CHECK(away IN (0,1)), revision INTEGER NOT NULL DEFAULT 0 CHECK(revision >= 0));
             INSERT OR IGNORE INTO operator_away(singleton,away,revision) VALUES(1,0,0);
             CREATE TABLE IF NOT EXISTS operator_away_workers (session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, protocol INTEGER NOT NULL);
             CREATE TABLE IF NOT EXISTS operator_away_requests (session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE, requested_seq INTEGER NOT NULL, elicitation_id TEXT NOT NULL, request TEXT NOT NULL, period INTEGER NOT NULL, resolved_seq INTEGER, action TEXT, PRIMARY KEY(session_id, requested_seq));
             ` + addFrontier + `
             UPDATE schema_compatibility SET minimum_compatible_version = 99 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(99, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 99;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: old daemons ignore structured Prompt content and encoded drafts,
	// sending marker text and losing images. Preserve legacy text rows unchanged.
	if version < 100 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TRIGGER IF NOT EXISTS startup_steps_session_deleted AFTER DELETE ON sessions
                 BEGIN DELETE FROM startup_steps WHERE session_id=OLD.session_id
                     AND group_id IS NULL AND json_type(step_json, '$.Prompt.prompt')='array'; END;
             UPDATE schema_compatibility SET minimum_compatible_version = 100 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(100, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 100;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: old writers address the singleton preference row and would
	// silently lose profile-specific choices. Preserve its value as the
	// empty-profile fallback while replacing the key with profile_id.
	if version < 101 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE subagent_preference RENAME TO subagent_preference_legacy;
             CREATE TABLE subagent_preference (
                 profile_id TEXT PRIMARY KEY NOT NULL,
                 policy TEXT NOT NULL CHECK(json_valid(policy))
             ) STRICT;
             INSERT INTO subagent_preference(profile_id, policy)
                 SELECT '', policy FROM subagent_preference_legacy WHERE singleton=1;
             DROP TABLE subagent_preference_legacy;
             UPDATE schema_compatibility SET minimum_compatible_version = 101 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(101, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 101;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot recover a Restart-owned session handoff
	// and would sweep its archive or restore a stale full checkpoint instead.
	if version < 102 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "session_restart_intents", "handoff_json"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE session_restart_intents ADD COLUMN handoff_json TEXT CHECK(handoff_json IS NULL OR json_valid(handoff_json));`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             UPDATE schema_compatibility SET minimum_compatible_version = 102 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(102, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 102;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: independent observations have no session/profile foreign
	// keys. Older readers ignore them and older writers leave them intact,
	// including when updating the reset cache or deleting sessions.
	if version < 103 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS quota_history (
                 id INTEGER PRIMARY KEY,
                 identity TEXT NOT NULL,
                 profile_id TEXT NOT NULL,
                 harness TEXT NOT NULL,
                 sampled_at_epoch_seconds INTEGER NOT NULL,
                 body TEXT NOT NULL CHECK(json_valid(body))
             ) STRICT;
             CREATE INDEX IF NOT EXISTS quota_history_profile_time
                 ON quota_history(profile_id, sampled_at_epoch_seconds, id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (103, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 103;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons do not maintain SQL-backed pending push
	// findings when resolving reviews. Refuse their reads and writes.
	if version < 104 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN push_findings TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 104 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (104, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 104;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode durable OverrideReview actions.
	// Refuse their reads and writes before the new action can be queued.
	if version < 105 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 105 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (105, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 105;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons discard active reviewer groups, per-session
	// reviewer count, and aggregate failure metadata in stored JSON updates.
	if version < 106 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN active_group TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 106 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (106, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 106;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode durable SessionReview::Inherit
	// values in stored JSON. Refuse their reads and writes before one is saved.
	if version < 107 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 107 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (107, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 107;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older state validators reject reviewer sessions owned by a
	// managed child. Refuse their reads and writes before saving that shape.
	if version < 108 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 108 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (108, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 108;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older writers cannot preserve pending follow-up and bounded
	// retry state, so a handoff could silently lose coverage or retry forever.
	if version < 109 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN pending_followup INTEGER NOT NULL DEFAULT 0 CHECK(pending_followup IN (0, 1));
             ALTER TABLE turn_review_state ADD COLUMN forward_attempts INTEGER NOT NULL DEFAULT 0 CHECK(forward_attempts BETWEEN 0 AND 255);
             UPDATE schema_compatibility SET minimum_compatible_version = 109 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (109, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 109;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older readers require ActiveReviewGroup `reviewer` and reject
	// SessionReview `reviewers` and retained legacy override fields.
	if version < 110 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 110 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (110, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 110;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older writers would drop a session's Oracle choice on update,
	// and older daemons cannot decode AskOracle actions or Oracle-kind children.
	if version < 111 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;`); err != nil {
			return err
		}
		if has, err := tableHasColumn(connection, "sessions", "oracle"); err != nil {
			return err
		} else if !has {
			if _, err := connection.Exec(`ALTER TABLE sessions ADD COLUMN oracle INTEGER NOT NULL DEFAULT 1 CHECK(oracle IN (0, 1));`); err != nil {
				return err
			}
		}
		if has, err := tableHasColumn(connection, "sessions", "oracle_choice"); err != nil {
			return err
		} else if !has {
			if _, err := connection.Exec(`ALTER TABLE sessions ADD COLUMN oracle_choice TEXT CHECK(oracle_choice IS NULL OR json_valid(oracle_choice));`); err != nil {
				return err
			}
		}
		if _, err := connection.Exec(`CREATE TABLE IF NOT EXISTS oracle_preference (
                 profile_id TEXT PRIMARY KEY,
                 enabled INTEGER NOT NULL CHECK(enabled IN (0, 1))
             );
             UPDATE schema_compatibility SET minimum_compatible_version = 111 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (111, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 111;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: clearing a nullable override changes no stored shape; older
	// readers and writers already support absent manual titles (as in the compatible
	// turn-profile backfill). Keep the existing compatibility floor.
	if version < 112 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			rows, err := transaction.Query(`SELECT s.session_id, s.title FROM sessions s
                 WHERE s.session_title_override = s.title
                   AND NOT EXISTS (SELECT 1 FROM subagent_sessions a
                                   WHERE a.child_session_id = s.session_id)`)
			if err != nil {
				return err
			}
			type candidate struct{ id, title string }
			var candidates []candidate
			for rows.Next() {
				var row candidate
				if err := rows.Scan(&row.id, &row.title); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, row)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for _, row := range candidates {
				// Creation inputs change during provisioning, moves and bundle
				// renames. Match the approved placeholder shape instead.
				project, profile, found := strings.Cut(row.title, " via ")
				if found &&
					project != "" &&
					profile != "" &&
					strings.IndexFunc(project, unicode.IsSpace) < 0 &&
					strings.IndexFunc(profile, unicode.IsSpace) < 0 {
					// Advance updated_at as a rename does, so SessionWiki's
					// change token moves and an indexed archive is refreshed.
					if _, err := transaction.Exec(`UPDATE sessions SET session_title_override = NULL,
                             updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now')
                         WHERE session_id = ?1`, row.id); err != nil {
						return err
					}
				}
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (112, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 112;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older daemons reject answered_through in persisted outcome JSON.
	if version < 113 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 113 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (113, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 113;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot decode durable per-finding
	// `override_review` or `set_review_baseline` requests, and never clear the
	// declined findings when a baseline moves, so a later daemon would tell
	// reviewers to skip findings of a scope that no longer exists.
	if version < 114 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN declined_findings TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 114 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (114, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 114;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: retire obsolete turn orchestration without changing columns
	// or the push-group format. Older readers can still read and write rows.
	if version < 115 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE turn_review_state
             SET active_group = NULL, active = NULL, pending_forward = NULL,
                 child_session_id = NULL, pending_followup = 0, forward_attempts = 0
             WHERE pending_forward IS NOT NULL
                OR (active_group IS NOT NULL
                    AND coalesce(json_extract(active_group, '$.scope'), 'turn_delta') <> 'pushable_commits');
             UPDATE turn_review_state SET pending_followup = 0;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (115, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 115;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: limits `prompt_history` to prompts of top-level sessions
	// that still exist, and adds a full-text index over it. The migration
	// deletes the spawn instructions recorded for sub-agent children and the
	// prompts of destroyed sessions. Triggers then keep both rules for every
	// writer: a prompt is stored only while its session exists and is not a
	// child, registering a child removes what was stored for it, and
	// destroying a session removes its prompts. Writers are serialized, so a
	// prompt racing a destroy lands either before it, and is removed, or
	// after it, and is ignored.
	// It also adds a nullable `command_id` with a unique index per session;
	// older writers list their columns and leave it empty, which the index
	// allows. Older readers ignore the index. Older writers' inserts, deletes and
	// destroys fire the same triggers, so the table and the index follow their
	// writes; every shipped build links a bundled SQLite compiled with FTS5, so
	// they can run them. Fewer rows for older builds is a behaviour difference,
	// not lost data they rely on. The compatibility floor stays where it is.
	// A later migration that recreates `prompt_history`, `sessions` or
	// `subagent_sessions`, as revision 77 recreated `prompt_history`, drops
	// the triggers on that table and must create them again.
	if version < 116 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;`); err != nil {
			return err
		}
		// A prompt sent as a command is stored once per command, so a retried
		// command does not record its prompt again.
		if has, err := tableHasColumn(connection, "prompt_history", "command_id"); err != nil {
			return err
		} else if !has {
			if _, err := connection.Exec(`ALTER TABLE prompt_history ADD COLUMN command_id TEXT;`); err != nil {
				return err
			}
		}
		if _, err := connection.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS prompt_history_command
                 ON prompt_history(session_id, command_id) WHERE command_id IS NOT NULL;
             DELETE FROM prompt_history
                 WHERE session_id IN (SELECT child_session_id FROM subagent_sessions)
                    OR session_id NOT IN (SELECT session_id FROM sessions);
             CREATE TRIGGER IF NOT EXISTS prompt_history_top_level_only
                 BEFORE INSERT ON prompt_history
                 WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = new.session_id)
                   OR EXISTS (SELECT 1 FROM subagent_sessions
                              WHERE child_session_id = new.session_id)
                 BEGIN SELECT RAISE(IGNORE); END;
             CREATE TRIGGER IF NOT EXISTS prompt_history_child_registered
                 AFTER INSERT ON subagent_sessions BEGIN
                     DELETE FROM prompt_history WHERE session_id = new.child_session_id;
                 END;
             CREATE TRIGGER IF NOT EXISTS prompt_history_session_destroyed
                 AFTER DELETE ON sessions BEGIN
                     DELETE FROM prompt_history WHERE session_id = old.session_id;
                 END;
             CREATE VIRTUAL TABLE IF NOT EXISTS prompt_history_text USING fts5(
                 text, content='prompt_history', content_rowid='history_id',
                 tokenize='trigram');
             CREATE TRIGGER IF NOT EXISTS prompt_history_text_insert
                 AFTER INSERT ON prompt_history BEGIN
                     INSERT INTO prompt_history_text(rowid, text)
                         VALUES (new.history_id, new.text);
                 END;
             CREATE TRIGGER IF NOT EXISTS prompt_history_text_delete
                 AFTER DELETE ON prompt_history BEGIN
                     INSERT INTO prompt_history_text(prompt_history_text, rowid, text)
                         VALUES ('delete', old.history_id, old.text);
                 END;
             CREATE TRIGGER IF NOT EXISTS prompt_history_text_update
                 AFTER UPDATE OF text ON prompt_history BEGIN
                     INSERT INTO prompt_history_text(prompt_history_text, rowid, text)
                         VALUES ('delete', old.history_id, old.text);
                     INSERT INTO prompt_history_text(rowid, text)
                         VALUES (new.history_id, new.text);
                 END;
             INSERT INTO prompt_history_text(prompt_history_text) VALUES ('rebuild');
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (116, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 116;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: deletes only the `worker_restart_intents` rows of sessions
	// that are `stopped` and hold no target, so no worker can exist to
	// restart. A sub-agent's close left them behind. Older builds read and
	// write these rows per session, only while restarting or observing that
	// session's worker; a stopped session without a target has neither, and
	// a restart that finds no row begins a new one. No column, constraint or
	// stored value changes, so the compatibility floor stays where it is.
	if version < 117 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             DELETE FROM worker_restart_intents
                 WHERE session_id IN (
                     SELECT session_id FROM sessions
                     WHERE state = 'stopped'
                       AND NOT EXISTS (SELECT 1 FROM session_targets
                                       WHERE session_targets.session_id = sessions.session_id));
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (117, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 117;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: no table changes, but a sub-agent's prompt outcome now carries
	// what its worker observed (`work_facts`), stored in the materialized
	// session's `last_turn_outcome_json`, which a revision-117 daemon decodes
	// with `deny_unknown_fields` and would refuse; and a finished child's report
	// carries the facts in `mailbox_outbox.event_json`. A revision-117 daemon must
	// not write or read this store once either exists.
	if version < 118 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 118 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (118, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 118;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: older daemons cannot honor the accepted credential prohibition
	// and could restore GitHub authentication when resuming or syncing a session.
	if version < 119 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN no_github_credentials INTEGER NOT NULL DEFAULT 0;
             UPDATE schema_compatibility SET minimum_compatible_version = 119 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (119, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 119;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Compatible: adds an index only. Reading a parent's child messages joined
	// the outbox to each child by `target_session_id` with no index, scanning
	// every outbox row per child (27 s for a parent with 2,209 children).
	// Older builds read and write the same rows and SQLite maintains the index
	// for them, so the compatibility floor stays where it is.
	if version < 120 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE INDEX IF NOT EXISTS mailbox_outbox_target
                 ON mailbox_outbox(target_session_id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (120, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 120;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: rows that belong to a session which is gone (deleted, or
	// destroyed with data loss) are removed by triggers in the transaction
	// that removes the session, and an insert for a gone session is ignored,
	// so no ordering of writers can leave one behind. A revision-120 build
	// reads an enqueued event back after inserting it; when a trigger ignores
	// that insert the read fails and rolls back the build's whole write, so
	// older builds must not write this store.
	if version < 121 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TRIGGER IF NOT EXISTS session_rows_deleted AFTER DELETE ON sessions BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = OLD.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = OLD.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = OLD.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = OLD.session_id;
                 END;
             CREATE TRIGGER IF NOT EXISTS session_rows_destroyed
                 AFTER UPDATE OF state ON sessions
                 WHEN NEW.state = 'destroyed-with-data-loss' BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = NEW.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = NEW.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = NEW.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = NEW.session_id;
                 END;
             CREATE TRIGGER IF NOT EXISTS mailbox_outbox_live_target BEFORE INSERT ON mailbox_outbox
                 WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.target_session_id AND state <> 'destroyed-with-data-loss')
                 BEGIN SELECT RAISE(IGNORE); END;
             CREATE TRIGGER IF NOT EXISTS github_watch_items_live_creator
                 BEFORE INSERT ON github_watch_items
                 WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.creator_session_id AND state <> 'destroyed-with-data-loss')
                 BEGIN SELECT RAISE(IGNORE); END;
             CREATE TRIGGER IF NOT EXISTS github_watch_classifications_live_session
                 BEFORE INSERT ON github_watch_classifications
                 WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.session_id AND state <> 'destroyed-with-data-loss')
                 BEGIN SELECT RAISE(IGNORE); END;
             CREATE TRIGGER IF NOT EXISTS github_watch_classification_failures_live_session
                 BEFORE INSERT ON github_watch_classification_failures
                 WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.session_id AND state <> 'destroyed-with-data-loss')
                 BEGIN SELECT RAISE(IGNORE); END;
             DELETE FROM mailbox_outbox WHERE target_session_id NOT IN (
                 SELECT session_id FROM sessions WHERE state <> 'destroyed-with-data-loss');
             DELETE FROM github_watch_items WHERE creator_session_id NOT IN (
                 SELECT session_id FROM sessions WHERE state <> 'destroyed-with-data-loss');
             DELETE FROM github_watch_classifications WHERE session_id NOT IN (
                 SELECT session_id FROM sessions WHERE state <> 'destroyed-with-data-loss');
             DELETE FROM github_watch_classification_failures WHERE session_id NOT IN (
                 SELECT session_id FROM sessions WHERE state <> 'destroyed-with-data-loss');
             UPDATE schema_compatibility SET minimum_compatible_version = 121 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (121, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 121;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking: physical worker ownership survives logical session deletion.
	// Older writers can erase that evidence and remove a live worker's files.
	if version < 122 {
		if err := func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(environmentsSQL); err != nil {
				return err
			}
			if err := backfillEnvironments(transaction); err != nil {
				return err
			}
			if err := backfillMoveEnvironments(transaction); err != nil {
				return err
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version=122 WHERE singleton=1`); err != nil {
				return err
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version,applied_at) VALUES (122,strftime('%Y-%m-%dT%H:%M:%fZ','now'))`); err != nil {
				return err
			}
			if _, err := transaction.Exec(`PRAGMA user_version = 122`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: old readers show cleared drafts and old writers bypass revision ordering.
	if version < 123 {
		if err := func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE detached_drafts_v123 (
                 draft_id TEXT PRIMARY KEY CHECK(length(trim(draft_id)) > 0),
                 workspace_id TEXT NOT NULL REFERENCES workspaces(workspace_id),
                 session_id TEXT REFERENCES session_contexts(session_id),
                 source TEXT NOT NULL CHECK(length(trim(source)) > 0),
                 owner_pid INTEGER CHECK(owner_pid IS NULL OR owner_pid > 0),
                 saved_at TEXT NOT NULL,
                 revision INTEGER CHECK(revision IS NULL OR revision > 0),
                 text TEXT NOT NULL CHECK(length(text) > 0 OR revision IS NOT NULL),
                 recovered_at TEXT
             ) STRICT;
             INSERT INTO detached_drafts_v123(
                 draft_id, workspace_id, session_id, source, owner_pid,
                 saved_at, text, recovered_at, revision
             ) SELECT draft_id, workspace_id, session_id, source, owner_pid,
                      saved_at, text, recovered_at, NULL
                 FROM detached_drafts;
             DROP TABLE detached_drafts;
             ALTER TABLE detached_drafts_v123 RENAME TO detached_drafts;
             CREATE INDEX detached_drafts_workspace_recent
                 ON detached_drafts(workspace_id, saved_at DESC);
             CREATE UNIQUE INDEX detached_drafts_terminal_revision
                 ON detached_drafts(source, session_id)
                 WHERE revision IS NOT NULL;`); err != nil {
				return err
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version=123 WHERE singleton=1`); err != nil {
				return err
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version,applied_at) VALUES (123,strftime('%Y-%m-%dT%H:%M:%fZ','now'))`); err != nil {
				return err
			}
			if _, err := transaction.Exec(`PRAGMA user_version = 123`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: a session on a Nitro Sandbox host records the new `ssh-nitro`
	// target kind, and older readers treat an unknown kind as impossible
	// (their decoder is `unreachable!` on a kind the CHECK admitted). Refuse
	// their reads and writes before such a row can be stored. Two tables
	// constrain the kind: `session_targets` (revision 98) and the physical
	// ownership ledger `environment_workers` (revision 122). Their rows copy
	// over unchanged; no column is added.
	if version < 124 {
		if err := migrateNitroTargetKind(connection); err != nil {
			return err
		}
	}

	// Compatible: only expression indexes; previous readers and writers
	// keep the same turn bodies, and SQLite maintains them for their writes.
	if version < 125 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE INDEX IF NOT EXISTS session_turn_usage_completed_time
                 ON session_turn_usage(json_extract(body, '$.completed_at_ms'), session_id);
             CREATE INDEX IF NOT EXISTS materialized_sessions_active_usage
                 ON materialized_sessions(json_extract(active_turn_json, '$.started_at_ms'),
                     session_id, json_extract(active_turn_json, '$.command_id'))
                 WHERE active_turn_json IS NOT NULL;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (125, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 125;
             COMMIT;`); err != nil {
			return err
		}
	}

	// Breaking once: older snapshot writers delete unsupported sessions they
	// did not load. Revision 126 writers preserve them, so future harness kinds
	// require neither a schema change nor a new compatibility floor.
	if version < 126 {
		if err := removeHarnessConstraints(connection); err != nil {
			return err
		}
	}

	// Compatible: standalone push tables are neither read nor rewritten by older
	// controllers. No stored session JSON or existing constraints change.
	// Provisional revision: assign the final number when merging this lane.
	if version < 127 {
		if _, err := connection.Exec("BEGIN IMMEDIATE;" + webPushSQL +
			`INSERT INTO schema_migrations(version,applied_at) VALUES (127,strftime('%Y-%m-%dT%H:%M:%fZ','now')); PRAGMA user_version=127; COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds the operator-away transition time. Older daemons read
	// and update the table with explicit column lists, so they ignore the
	// column; a store written by an older daemon simply has no timestamp until
	// the next transition. The compatibility floor is unchanged.
	if version < 128 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "operator_away", "changed_at_ms"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE operator_away ADD COLUMN changed_at_ms INTEGER;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (128, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 128;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds a per-session notification mute. Older daemons read and
	// write sessions with explicit column lists, so the default applies to
	// anything they save; the flag is person-facing only and never gates work.
	if version < 129 {
		addColumn := ""
		if has, err := tableHasColumn(connection, "sessions", "notifications_ignored"); err != nil {
			return err
		} else if !has {
			addColumn = `ALTER TABLE sessions ADD COLUMN notifications_ignored INTEGER NOT NULL DEFAULT 0 CHECK(notifications_ignored IN (0,1));`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (129, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 129;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: `github_watch_items.creator_session_id` may be NULL, which an
	// older daemon decodes as a string and fails on; and interested-session
	// lifecycle rows in `mailbox_outbox.event_json` carry a `recipient` field
	// that an older daemon refuses with `deny_unknown_fields`.
	if version < 130 {
		if err := migrateGithubWatchFollowers(connection); err != nil {
			return err
		}
	}
	// Compatible: older writers preserve this nullable receipt through explicit
	// column lists. The trigger maintains the generation and invalidates receipts
	// when state/error changes, including writes by older daemons.
	if version < 131 {
		addColumns := ""
		for _, added := range [][2]string{
			{"dismissed_failure_json", "TEXT"},
			{"failure_generation", "INTEGER NOT NULL DEFAULT 0"},
		} {
			column, definition := added[0], added[1]
			has, err := tableHasColumn(connection, "sessions", column)
			if err != nil {
				return err
			}
			if !has {
				addColumns += `ALTER TABLE sessions ADD COLUMN ` + column + ` ` + definition + `;`
			}
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addColumns + `
             CREATE TRIGGER IF NOT EXISTS clear_dismissed_failure
             AFTER UPDATE OF state, last_error ON sessions
             WHEN NEW.state IS NOT OLD.state OR NEW.last_error IS NOT OLD.last_error
             BEGIN
                 UPDATE sessions SET dismissed_failure_json = NULL, failure_generation = failure_generation + 1 WHERE session_id = NEW.session_id;
             END;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (131, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 131;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: removes legacy size columns; older writers cannot preserve edits.
	if version < 132 {
		changes, err := migrate(connection)
		if err != nil {
			return err
		}
		Report(changes)
	}
	// Compatible: revision-132 Move writers name columns explicitly, preserving
	// this nullable intent (new rows default NULL). Exact operation-ID matching
	// makes stale IDs inert; retries that reuse an ID invalidate it via trigger.
	// NULL is conservative: cancellation alone never authorizes suspension.
	// Older daemons retain their pre-existing reaper behaviour, including a
	// destructive fallback to an older checkpoint if the Move row is lost.
	// Compatibility means no worse than before; only upgraded daemons fix it.
	if version < 133 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			addColumn := ""
			if has, err := tableHasColumn(transaction, "session_moves", "close_requested_operation_id"); err != nil {
				return err
			} else if !has {
				addColumn = `ALTER TABLE session_moves ADD COLUMN close_requested_operation_id TEXT NULL;`
			}
			if _, err := transaction.Exec(addColumn + `
             CREATE TRIGGER IF NOT EXISTS invalidate_move_close_intent
             AFTER UPDATE OF operation_id, operation_json ON session_moves
             WHEN NEW.close_requested_operation_id IS NOT NULL
               AND (NEW.operation_id IS NOT OLD.operation_id
                    OR json_extract(NEW.operation_json, '$.cancellation_requested') = 0)
             BEGIN
                 UPDATE session_moves SET close_requested_operation_id=NULL WHERE session_id=NEW.session_id;
             END;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (133, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=133;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Compatible: adds a table that records unfinished session creations.
	// Older daemons never read or write it and leave its rows intact when they
	// rewrite session rows; an older daemon that meets a provisioning session
	// fails it exactly as before, and the new daemon discards a leftover row
	// whose session is no longer creating. The compatibility floor stays.
	if version < 134 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS session_create_intents (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL,
                 remember_launch_choices INTEGER NOT NULL CHECK(remember_launch_choices IN (0, 1)),
                 created_at TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (134, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 134;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: old writers name columns; triggers retain their launch kinds too.
	// Leave kinds unknown when the authoritative launch record is gone.
	if version < 135 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if has, err := tableHasColumn(transaction, "subagent_accounting", "kind"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE subagent_accounting ADD COLUMN kind TEXT;`); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`CREATE TRIGGER IF NOT EXISTS subagent_accounting_kind_insert
             AFTER INSERT ON subagent_sessions BEGIN
                 UPDATE subagent_accounting
                 SET kind=COALESCE(json_extract(NEW.record_json, '$.kind'), 'worker')
                 WHERE child_session_id=NEW.child_session_id;
             END;
             CREATE TRIGGER IF NOT EXISTS subagent_accounting_kind_update
             AFTER UPDATE OF record_json ON subagent_sessions BEGIN
                 UPDATE subagent_accounting
                 SET kind=COALESCE(json_extract(NEW.record_json, '$.kind'), 'worker')
                 WHERE child_session_id=NEW.child_session_id;
             END;
             UPDATE subagent_accounting SET kind=(
                 SELECT COALESCE(json_extract(s.record_json, '$.kind'), 'worker')
                 FROM subagent_sessions s
                 WHERE s.child_session_id=subagent_accounting.child_session_id)
             WHERE kind IS NULL;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (135, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=135;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: older daemons cannot decode the writing_brief review phase, a seed's
	// brief, or a brief-writer registration in a stored active review group.
	// Refuse their reads and writes before any can be stored.
	if version < 136 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 136 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (136, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 136;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: finished review output is durable data that an older daemon
	// cannot preserve. It settles reviewers, clears the active group and
	// prunes their handbacks without writing `review_reports`, which would
	// lose a review's output irrecoverably. Refuse its reads and writes before
	// such a review can be lost; a store written by a newer daemon raises this
	// floor further still. The table itself is standalone; the floor is raised
	// for this preservation reason only. The trigger removes a session's
	// reports with the session itself, so a destroyed session cannot leave
	// unreachable handbacks behind. A later migration that recreates `sessions`
	// drops this trigger and must create it again.
	if version < 137 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS review_reports (
                 parent_session_id TEXT NOT NULL,
                 review_id TEXT NOT NULL,
                 role TEXT NOT NULL,
                 ordinal INTEGER NOT NULL,
                 command_id TEXT NOT NULL,
                 child_session_id TEXT,
                 profile TEXT NOT NULL DEFAULT '',
                 model TEXT,
                 effort TEXT,
                 handback TEXT,
                 verdict TEXT,
                 finished_at_ms INTEGER,
                 resolution TEXT,
                 updated_at_ms INTEGER NOT NULL,
                 PRIMARY KEY(parent_session_id, review_id, role)
             );
             CREATE INDEX IF NOT EXISTS review_reports_finished
                 ON review_reports(parent_session_id, finished_at_ms DESC);
             CREATE TRIGGER IF NOT EXISTS review_reports_session_destroyed
                 AFTER DELETE ON sessions BEGIN
                     DELETE FROM review_reports WHERE parent_session_id = OLD.session_id;
                 END;
             UPDATE schema_compatibility SET minimum_compatible_version = 137 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (137, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 137;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: older daemons neither read nor write the new push ledger.
	// Their episode tables remain available and the compatibility floor stays put.
	if version < 138 {
		if _, err := connection.Exec("BEGIN IMMEDIATE;" + webPushEntriesSQL +
			`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (138, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 138;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: older readers and writers leave the independent alert ledger intact.
	if version < 139 {
		if _, err := connection.Exec("BEGIN IMMEDIATE;" + alertEventsSQL +
			`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (139, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 139;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: older session deletion also runs this trigger; the indexes only speed
	// its lookups, and no existing data shape changes.
	if version < 140 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
            CREATE INDEX IF NOT EXISTS push_entries_session ON push_entries(session);
            CREATE TRIGGER IF NOT EXISTS alert_events_session_destroyed AFTER DELETE ON sessions BEGIN
                DELETE FROM alert_events WHERE destination=OLD.session_id OR identity IN
                    (SELECT identity FROM push_entries WHERE session=OLD.session_id);
            END;
            INSERT INTO schema_migrations(version,applied_at) VALUES(140,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
            PRAGMA user_version=140;
            COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: these non-unique indexes change only access paths. Older
	// daemons do not name the replaced index, and SQLite maintains the new
	// indexes on their writes. Constraints and stored data are unchanged.
	if version < 141 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE INDEX IF NOT EXISTS environment_workers_environment
                 ON environment_workers(environment_id, worker_session_id, lease_id);

             -- Session deletion also runs environment and watch cleanup.
             CREATE INDEX IF NOT EXISTS api_idempotency_session
                 ON api_idempotency(session_id);
             CREATE INDEX IF NOT EXISTS environments_owner
                 ON environments(owner_session_id, phase);
             CREATE INDEX IF NOT EXISTS environments_target_lease
                 ON environments(target_lease_id) WHERE target_lease_id IS NOT NULL;
             CREATE INDEX IF NOT EXISTS environment_bindings_environment
                 ON environment_bindings(environment_id);
             CREATE INDEX IF NOT EXISTS retained_move_sources_environment
                 ON retained_move_sources(environment_id) WHERE environment_id IS NOT NULL;
             CREATE INDEX IF NOT EXISTS session_moves_source_environment
                 ON session_moves(source_environment_id) WHERE source_environment_id IS NOT NULL;
             CREATE INDEX IF NOT EXISTS github_watch_items_creator
                 ON github_watch_items(creator_session_id);
             CREATE INDEX IF NOT EXISTS github_watch_classifications_session
                 ON github_watch_classifications(session_id);
             CREATE INDEX IF NOT EXISTS github_watch_classification_failures_session
                 ON github_watch_classification_failures(session_id);

             CREATE INDEX IF NOT EXISTS mailbox_outbox_subagent_messages
                 ON mailbox_outbox(target_session_id) WHERE event_key LIKE 'subagent-message-%';
             -- Only unaccepted rows are polled, in per-target delivery order.
             DROP INDEX IF EXISTS mailbox_outbox_pending;
             CREATE INDEX IF NOT EXISTS mailbox_outbox_pending_target
                 ON mailbox_outbox(target_session_id, created_at, event_key)
                 WHERE accepted_at IS NULL;
             CREATE INDEX IF NOT EXISTS materialized_sessions_pending_elicitations
                 ON materialized_sessions(session_id) WHERE pending_elicitations_json != '[]';

             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (141, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 141;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: checkpoint archives now carry the worker's accepted,
	// undelivered mail in their canonical session (archive schema 13). Older
	// daemons reject that field, so they could not resume a session this
	// daemon suspended, and the mail the daemon already marked accepted would
	// be lost with it. Refuse their reads and writes. No table changes.
	if version < 142 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 142 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (142, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 142;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: saved permission forms can name their tool call. Older
	// readers reject the new field and cannot replay these forms.
	if version < 143 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 143 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (143, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 143;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: older archive readers cannot restore an origin-delta archive
	// after suspend removes its independent clone.
	if version < 144 {
		if err := migrateOriginDeltaArchives(connection); err != nil {
			return err
		}
	}
	// Breaking: a session's review state holds a list of open reviews
	// (`open_reviews`) and a list of findings records (`push_findings`), so
	// reviews of disjoint worktrees can run at the same time. The single
	// `active` and `active_group` columns move into `open_reviews`, and
	// `push_findings` becomes a JSON array. Older daemons read the removed
	// columns and a single findings object, so they would see no open review
	// and could start a second review over a restored one.
	if version < 145 {
		// A store that already has the list shape only needs the revision.
		convert := ""
		if has, err := tableHasColumn(connection, "turn_review_state", "active"); err != nil {
			return err
		} else if has {
			convert = `ALTER TABLE turn_review_state ADD COLUMN open_reviews TEXT NOT NULL DEFAULT '[]';
             UPDATE turn_review_state
                 SET open_reviews = json_array(json_object(
                     'active', active,
                     'group', CASE WHEN active_group IS NULL THEN NULL ELSE json(active_group) END
                 ))
                 WHERE active IS NOT NULL OR active_group IS NOT NULL;
             UPDATE turn_review_state
                 SET push_findings = json_array(json(push_findings))
                 WHERE push_findings IS NOT NULL;
             ALTER TABLE turn_review_state DROP COLUMN active;
             ALTER TABLE turn_review_state DROP COLUMN active_group;`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + convert + `
             UPDATE schema_compatibility SET minimum_compatible_version = 145 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (145, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 145;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: checkpoint archives now carry worker-owned native-session-use
	// evidence in their canonical session (archive schema 15). Older daemons
	// reject that field (`deny_unknown_fields`), so they cannot read or resume
	// sessions suspended by this daemon. Refuse their reads and writes. No
	// table changes.
	if version < 146 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 146 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (146, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 146;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: persists typed suspend consent (`closing_consent`) on `sessions`
	// when entering `Closing`. Older daemons do not read this column, so crash
	// recovery on a pre-147 daemon would checkpoint a `without_checkpoint` close
	// or discard without the user's `Shown` consent list.
	if version < 147 {
		addCol := ""
		if has, err := tableHasColumn(connection, "sessions", "closing_consent"); err != nil {
			return err
		} else if !has {
			addCol = `ALTER TABLE sessions ADD COLUMN closing_consent TEXT CHECK(closing_consent IS NULL OR json_valid(closing_consent));`
		}
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             ` + addCol + `
             UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (147, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 147;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: adds the `host_snapshot_cache` table to track host-side
	// snapshot archive copies for resume reuse, Destroy cleanup, and 48-hour
	// expiry. Older revision-147 daemons ignore the new table and no existing
	// schema or data changes.
	if version < 148 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS host_snapshot_cache (
                 id INTEGER PRIMARY KEY AUTOINCREMENT,
                 session_id TEXT NOT NULL,
                 host TEXT NOT NULL,
                 sha256 TEXT NOT NULL,
                 path TEXT NOT NULL,
                 written_at TEXT NOT NULL
             );
             CREATE INDEX IF NOT EXISTS host_snapshot_cache_host_sha256
             ON host_snapshot_cache(host, sha256);
             CREATE INDEX IF NOT EXISTS host_snapshot_cache_session
             ON host_snapshot_cache(session_id);
             CREATE INDEX IF NOT EXISTS host_snapshot_cache_written_at
             ON host_snapshot_cache(written_at);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (148, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 148;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Breaking: replaces `MoveOperation` shape (cross-target/in-place phases,
	// transport grants, in-place state) and adds `ec2_move_grants` and
	// `daemon_instance_metadata`. Older daemons decode `MoveOperation` with
	// `deny_unknown_fields` and treat decode failure as no intent, risking
	// overlooking active moves and their grants.
	if version < 149 {
		if _, err := connection.Exec(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS ec2_move_grants (
                 security_group_id TEXT NOT NULL,
                 cidr_ip TEXT NOT NULL,
                 port INTEGER NOT NULL,
                 state TEXT NOT NULL,
                 users_json TEXT NOT NULL CHECK(json_valid(users_json)),
                 absent_checks INTEGER NOT NULL DEFAULT 0,
                 attempt_id INTEGER NOT NULL DEFAULT 0,
                 updated_at TEXT NOT NULL,
                 PRIMARY KEY (security_group_id, cidr_ip, port)
             );
             CREATE TABLE IF NOT EXISTS daemon_instance_metadata (
                 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                 instance_id TEXT NOT NULL,
                 created_at TEXT NOT NULL
             );
             UPDATE schema_compatibility SET minimum_compatible_version = 149 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (149, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 149;
             COMMIT;`); err != nil {
			return err
		}
	}
	// Compatible: older readers ignore the new nullable columns. Older writers
	// name columns explicitly, so a category this build records survives their
	// inserts and updates. The compatibility floor stays at 149.
	if version < 150 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if has, err := tableHasColumn(transaction, "session_turn_selections", "category"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE session_turn_selections ADD COLUMN category TEXT;`); err != nil {
					return err
				}
			}
			if has, err := tableHasColumn(transaction, "subagent_accounting", "category"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE subagent_accounting ADD COLUMN category TEXT;`); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (150, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=150;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: older writers drop `sessions.supervisors` on update and older
	// readers reject `supervisor: true` in `subagent_sessions.record_json` due
	// to `deny_unknown_fields`. Raise `minimum_compatible_version` to 151 in
	// the same transaction.
	if version < 151 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if has, err := tableHasColumn(transaction, "sessions", "supervisors"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE sessions ADD COLUMN supervisors INTEGER NOT NULL DEFAULT 0;`); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS supervisor_preference (
                 profile_id TEXT PRIMARY KEY,
                 enabled INTEGER NOT NULL
             );
             UPDATE schema_compatibility
                 SET minimum_compatible_version = 151
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (151, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=151;`); err != nil {
				return err
			}
			if has, err := tableHasColumn(transaction, "session_contexts", "profile_id"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE session_contexts ADD COLUMN profile_id TEXT;`); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`UPDATE session_contexts
                 SET profile_id = (SELECT last_profile FROM sessions
                                   WHERE sessions.session_id = session_contexts.session_id)
                 WHERE profile_id IS NULL;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: revision-151 placement writes would rebind a target-bearing
	// owned child to its parent's environment. Older strict record_json readers
	// also reject resume_with_parent. Fold the legacy supervisor switches into
	// the Mjolnir policy without removing the old schema or runtime switches.
	if version < 152 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if err := migrateOrchestratorPolicies(transaction); err != nil {
				return err
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = ?1 WHERE singleton = 1`, 152); err != nil {
				return err
			}
			if _, err := transaction.Exec(`INSERT INTO schema_migrations(version, applied_at)
                 VALUES (152, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=152;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 153 is breaking: older readers cannot resolve spilled bodies,
	// and older writers can replace the body without clearing its detail pointer.
	if version < 153 {
		if err := migrateTranscriptMetadataV153(connection); err != nil {
			return err
		}
	}
	// Compatible: deduplicates identical legacy drafts while preserving user
	// text, the schema and the revisioned terminal draft contract.
	if version < 154 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`DELETE FROM detached_drafts AS legacy
              WHERE legacy.revision IS NULL AND legacy.recovered_at IS NULL
                AND EXISTS (
                    SELECT 1 FROM detached_drafts AS current
                    WHERE current.revision IS NOT NULL AND current.recovered_at IS NULL
                      AND current.text <> '' AND current.workspace_id = legacy.workspace_id
                      AND current.session_id IS legacy.session_id AND current.text = legacy.text
                );
             DELETE FROM detached_drafts WHERE draft_id IN (
                 SELECT draft_id FROM (
                     SELECT draft_id, row_number() OVER (
                         PARTITION BY workspace_id, COALESCE(session_id, ''), text
                         ORDER BY saved_at DESC, draft_id DESC
                     ) AS rank
                     FROM detached_drafts WHERE revision IS NULL AND recovered_at IS NULL
                 ) WHERE rank > 1
             );
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (154, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=154;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 155 is breaking: older daemons restage sessions without updating
	// staged_aws_profile, leaving it out of sync with aws-config and AWS_PROFILE.
	// The restart intent carries that selection until the worker is ready.
	if version < 155 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if has, err := tableHasColumn(transaction, "sessions", "staged_aws_profile"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE sessions ADD COLUMN staged_aws_profile TEXT;`); err != nil {
					return err
				}
			}
			if has, err := tableHasColumn(transaction, "worker_restart_intents", "staged_aws_profile"); err != nil {
				return err
			} else if !has {
				if _, err := transaction.Exec(`ALTER TABLE worker_restart_intents ADD COLUMN staged_aws_profile TEXT;`); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility
                 SET minimum_compatible_version = 155 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (155, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=155;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 156 is breaking: older daemons ignore `region` and
	// `aws_profile` on ec2_move_grants and would query or reconcile
	// non-default-region grants against the wrong AWS region/profile.
	if version < 156 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			for _, column := range []string{"region", "aws_profile"} {
				if has, err := tableHasColumn(transaction, "ec2_move_grants", column); err != nil {
					return err
				} else if !has {
					if _, err := transaction.Exec("ALTER TABLE ec2_move_grants ADD COLUMN " + column + " TEXT;"); err != nil {
						return err
					}
				}
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility
                 SET minimum_compatible_version = 156 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (156, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=156;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 157 is breaking, for two reasons that ship together.
	// Recorded target runtimes keep secret-sourced environment entries as
	// `environment_references`: an older daemon rewrites `target_runtime_json`
	// without the field, silently dropping those variables at the next launch.
	// And a managed checkout's path derives from its descriptor, so its
	// `project_directory` is NULL: an older daemon rejects such a record, and
	// reads NULL as a bundle workspace.
	// `target_secret_scrub_pending` marks a store upgraded from an earlier
	// revision, whose recorded runtimes may hold resolved secrets the daemon
	// rewrites once at its next start; a new store never gets the row.
	// Work is O(rows of `subagent_sessions`), two triggers, and four existence
	// probes; no large blob table is scanned. Existing
	// `sessions.project_directory` values stay: a legacy sub-agent whose
	// parent is gone has no other record of its path.
	if version < 157 {
		if err := func() error {
			// The rewrite below frees pages that held resolved secrets: zero
			// them, and drop the log frames that still hold the earlier page
			// images. Both cost in proportion to the rows rewritten, unlike a
			// `VACUUM` of a store that is gigabytes of transcripts. A reader
			// holding the log leaves the truncation to the repair that
			// follows this upgrade.
			secure, err := enableSecureDelete(connection)
			if err != nil {
				return err
			}
			defer secure.restore()
			scrubbed, err := func() (int64, error) {
				transaction, err := connection.BeginWith(TransactionImmediate)
				if err != nil {
					return 0, err
				}
				defer transaction.Rollback()
				// Reviewer launches recorded the profile's resolved
				// environment, which the launch now takes from the live
				// profile.
				result, err := transaction.Exec(`UPDATE subagent_sessions
                SET record_json = json_remove(record_json, '$.reviewer_launch.environment')
              WHERE json_type(record_json, '$.reviewer_launch.environment') IS NOT NULL`)
				if err != nil {
					return 0, err
				}
				scrubbed, err := result.RowsAffected()
				if err != nil {
					return 0, err
				}
				if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS target_secret_scrub_pending (
                 singleton INTEGER PRIMARY KEY CHECK(singleton = 1)
             ) STRICT;
             INSERT OR IGNORE INTO target_secret_scrub_pending(singleton)
                 SELECT 1 WHERE EXISTS(SELECT 1 FROM sessions)
                     OR EXISTS(SELECT 1 FROM session_moves)
                     OR EXISTS(SELECT 1 FROM retained_move_sources)
                     OR EXISTS(SELECT 1 FROM environments)
                     OR EXISTS(SELECT 1 FROM environment_workers);
             DROP TRIGGER IF EXISTS project_discovery_insert;
             DROP TRIGGER IF EXISTS project_discovery_update;
             CREATE TRIGGER project_discovery_insert AFTER INSERT ON sessions
                WHEN NEW.project_directory IS NOT NULL OR NEW.managed_worktree IS NOT NULL BEGIN
                    INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                    VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                END;
             CREATE TRIGGER project_discovery_update AFTER UPDATE OF project_directory,managed_worktree,target_template_id ON sessions
                WHEN (NEW.project_directory IS NOT NULL OR NEW.managed_worktree IS NOT NULL) AND
                    (NEW.project_directory IS NOT OLD.project_directory
                    OR NEW.managed_worktree IS NOT OLD.managed_worktree
                    OR NEW.target_template_id IS NOT OLD.target_template_id) BEGIN
                    INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                    VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                END;
             UPDATE schema_compatibility
                 SET minimum_compatible_version = 157 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (157, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=157;`); err != nil {
					return 0, err
				}
				return scrubbed, transaction.Commit()
			}()
			if err != nil {
				return err
			}
			if scrubbed > 0 {
				if _, err := truncateWAL(connection, "migration 157"); err != nil {
					return err
				}
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	// Revision 158 is compatible: additive Move credential authority, ignored
	// by older readers/writers; existing rows and formats remain unchanged.
	if version < 158 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS pending_retired_logins (
                 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL CHECK(length(trim(operation_id)) > 0),
                 source_profile_id TEXT NOT NULL CHECK(length(trim(source_profile_id)) > 0),
                 harness_kind TEXT NOT NULL CHECK(length(trim(harness_kind)) > 0),
                 store_id TEXT NOT NULL CHECK(length(trim(store_id)) > 0),
                 PRIMARY KEY (session_id, operation_id)
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (158, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=158;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 159 is breaking: sessions.closing_consent JSON may include
	// history_only, which older daemons reject via deny_unknown_fields
	// during crash recovery. O(1): only compatibility metadata changes; no
	// session rows are scanned.
	if version < 159 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 159 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (159, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=159;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 160 is breaking: session_checkpoints.archive_path holds a bare
	// file name for archives under sessions/ so the store resolves them in
	// whatever directory it now lives in. Older binaries read the column
	// verbatim and reject a relative archive path on resume.
	// O(1) on large tables: session_checkpoints has one small row per
	// suspended session.
	if version < 160 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if sessionsRoot != nil {
				if err := relativizeCheckpointArchivePaths(transaction, *sessionsRoot); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 160 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (160, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=160;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 161 is breaking: it adds the nullable `machine_id` placement
	// column to `session_targets` and `environment_workers`. Older binaries
	// rewrite `session_targets` with DELETE plus INSERT and would drop the
	// column on every session save. `environment_workers` alone would be
	// compatible, because its writer upserts named columns and keeps the rest.
	// O(1) DDL plus an update of the two small placement tables: local rows
	// get `'local'` here; SSH and legacy EC2 rows stay NULL until the daemon
	// fills them from the target template at load.
	if version < 161 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			for _, table := range []string{"session_targets", "environment_workers"} {
				present, err := tableHasColumn(transaction, table, "machine_id")
				if err != nil {
					return err
				}
				if !present {
					if _, err := transaction.Exec("ALTER TABLE " + table + " ADD COLUMN machine_id TEXT;"); err != nil {
						return err
					}
				}
			}
			if _, err := transaction.Exec(`UPDATE session_targets SET machine_id = 'local'
                 WHERE machine_id IS NULL
                   AND kind IN ('local-bare','local-podman','local-docker','apple-container');
             UPDATE environment_workers SET machine_id = 'local'
                 WHERE machine_id IS NULL
                   AND kind IN ('local-bare','local-podman','local-docker','apple-container');
             UPDATE schema_compatibility SET minimum_compatible_version = 161 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (161, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=161;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 162 is breaking: store_fence marks a store that was moved to
	// another machine. Older binaries do not read it and would start a daemon
	// on a fenced store, so the floor rises in the same transaction.
	// O(1): one new empty table; no existing row is touched.
	if version < 162 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS store_fence (
                 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                 destination TEXT NOT NULL,
                 fenced_at TEXT NOT NULL,
                 fenced_host TEXT NOT NULL,
                 fenced_data_dir BLOB NOT NULL,
                 note TEXT
             ) STRICT;
             UPDATE schema_compatibility SET minimum_compatible_version = 162 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (162, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=162;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 163 is breaking: older readers cannot decode host-bare
	// placements, and older writers would discard their additional fields.
	if version < 163 {
		if err := migrateHostBareTargetKind(connection); err != nil {
			return err
		}
	}
	// Revision 164 is breaking: older readers ignore pinned legacy
	// project-memory identities and compute different directories after
	// migration. O(1) DDL.
	if version < 164 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS session_memory_keys (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 memory_key TEXT NOT NULL CHECK(length(trim(memory_key)) > 0)
             ) STRICT;
             UPDATE schema_compatibility SET minimum_compatible_version = 164 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (164, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=164;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 165 is breaking: the report triggers that mirrored a child's
	// recorded report directory into its environment are removed. An older
	// writer would record the child's directory but, with no trigger, stop
	// recording the environment's obligation to capture and remove it, so its
	// writes would silently lose data the next writer reads.
	if version < 165 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			// The existing ledger rows name the environment that was bound
			// when each report directory was written. Re-deriving them from
			// today's bindings would move an old path into a new environment
			// whose target never held it.
			if _, err := transaction.Exec(`DROP TRIGGER IF EXISTS environment_report_registered;
             DROP TRIGGER IF EXISTS environment_report_updated;
             UPDATE schema_compatibility SET minimum_compatible_version = 165 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (165, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=165;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 166 is compatible: additive sidecar tables are ignored by 165
	// readers and writers; creation is O(1) DDL.
	if version < 166 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS role_assignment_state (id INTEGER PRIMARY KEY CHECK (id = 1), snapshot_json TEXT NOT NULL, updated_at_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS role_assignment_changes (id INTEGER PRIMARY KEY AUTOINCREMENT, changed_at_ms INTEGER NOT NULL, summary TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_role_assignment_changes_time ON role_assignment_changes (changed_at_ms);
            INSERT INTO schema_migrations(version, applied_at) VALUES (166, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version=166;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: removes classifications and creator/lifecycle columns,
	// replacing them with per-session subscriptions, tool cursors and
	// self-actions.
	if version < 167 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			deleted := goneSessionRowsV167SQL("OLD")
			destroyed := goneSessionRowsV167SQL("NEW")
			if _, err := transaction.Exec(`
            CREATE TABLE github_watch_subscriptions(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, session_id TEXT NOT NULL, role TEXT NOT NULL, subscribed_at TEXT NOT NULL, PRIMARY KEY(owner, repo, number, session_id)) STRICT;
            CREATE INDEX github_watch_subscriptions_session ON github_watch_subscriptions(session_id);
            CREATE TABLE github_watch_tool_cursors(session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, scanned_update_ordinal INTEGER NOT NULL DEFAULT -1, clear_ordinal INTEGER NOT NULL DEFAULT 0) STRICT;
            CREATE TABLE github_watch_self_actions(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, session_id TEXT NOT NULL, tool_stable_id TEXT NOT NULL, github_event_kind TEXT, github_event_id INTEGER, started_at_ms INTEGER NOT NULL, completed_at_ms INTEGER NOT NULL, PRIMARY KEY(owner, repo, number, session_id, tool_stable_id)) STRICT;
            CREATE INDEX github_watch_self_actions_item ON github_watch_self_actions(owner, repo, number);
            CREATE INDEX github_watch_self_actions_session ON github_watch_self_actions(session_id);
            INSERT OR IGNORE INTO github_watch_subscriptions SELECT w.owner, w.repo, w.number, w.creator_session_id, 'creator', w.created_at FROM github_watch_items w JOIN sessions s ON s.session_id = w.creator_session_id WHERE w.creator_session_id IS NOT NULL AND s.state <> 'destroyed-with-data-loss';
            DROP TRIGGER IF EXISTS session_rows_deleted;
            DROP TRIGGER IF EXISTS session_rows_destroyed;
            DROP TRIGGER IF EXISTS github_watch_items_live_creator;
            DROP TRIGGER IF EXISTS github_watch_classifications_live_session;
            DROP TRIGGER IF EXISTS github_watch_classification_failures_live_session;
            DROP INDEX IF EXISTS github_watch_items_creator;
            DROP INDEX IF EXISTS github_watch_classifications_session;
            DROP INDEX IF EXISTS github_watch_classification_failures_session;
            CREATE TABLE github_watch_items_v167(owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, kind TEXT NOT NULL, title TEXT NOT NULL, url TEXT NOT NULL, created_at TEXT NOT NULL, timeline_at TEXT NOT NULL DEFAULT '', timeline_id INTEGER NOT NULL DEFAULT 0, review_comments_at TEXT NOT NULL DEFAULT '', review_comments_id INTEGER NOT NULL DEFAULT 0, processed_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(owner, repo, number)) STRICT;
            INSERT INTO github_watch_items_v167 SELECT w.owner, w.repo, w.number, w.kind, w.title, w.url, w.created_at, w.timeline_at, w.timeline_id, w.review_comments_at, w.review_comments_id, w.processed_at FROM github_watch_items w WHERE EXISTS (SELECT 1 FROM github_watch_subscriptions s WHERE s.owner=w.owner AND s.repo=w.repo AND s.number=w.number);
            DROP TABLE github_watch_items;
            ALTER TABLE github_watch_items_v167 RENAME TO github_watch_items;
            DROP TABLE github_watch_classifications;
            DROP TABLE github_watch_classification_failures;
            INSERT OR IGNORE INTO github_watch_tool_cursors(session_id, scanned_update_ordinal, clear_ordinal) SELECT s.session_id, COALESCE(m.applied_event_ordinal, 0), COALESCE(f.through_ordinal, 0) FROM sessions s LEFT JOIN materialized_sessions m ON m.session_id = s.session_id LEFT JOIN mailbox_reset_frontiers f ON f.session_id = s.session_id WHERE s.state <> 'destroyed-with-data-loss';
            CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN ` + deleted + ` END;
            CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN ` + destroyed + ` END;
            CREATE TRIGGER github_watch_subscriptions_live_session BEFORE INSERT ON github_watch_subscriptions WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id=NEW.session_id AND state <> 'destroyed-with-data-loss') BEGIN SELECT RAISE(IGNORE); END;
            CREATE TRIGGER github_watch_self_actions_live_session BEFORE INSERT ON github_watch_self_actions WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id=NEW.session_id AND state <> 'destroyed-with-data-loss') BEGIN SELECT RAISE(IGNORE); END;
            UPDATE schema_compatibility SET minimum_compatible_version = 167 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (167, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version=167;
        `); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older writers would advance projections without the mailbox
	// sidecar.
	if version < 168 {
		if err := func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`
            CREATE TABLE IF NOT EXISTS mailbox_delivery_state (
                session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                event_key TEXT NOT NULL, sender_session_id TEXT, from_parent INTEGER NOT NULL DEFAULT 0,
                delivery_path TEXT, carrier_command_id TEXT, explicitly_acknowledged INTEGER NOT NULL DEFAULT 0,
                accepted_ordinal INTEGER, claimed_ordinal INTEGER, updated_at_ms INTEGER NOT NULL,
                discarded_reason TEXT,
                PRIMARY KEY(session_id, event_key)
            ) STRICT;
            CREATE TABLE IF NOT EXISTS subagent_turn_handbacks (
                session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                root_command_id TEXT NOT NULL, message TEXT NOT NULL, recorded_at_ms INTEGER NOT NULL,
                PRIMARY KEY(session_id, root_command_id)
            ) STRICT;
            UPDATE schema_compatibility SET minimum_compatible_version = 168 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (168, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version=168;
        `); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 169 is breaking: session_moves.operation_json may include
	// `in_place_destination_committed` when a cross-harness in-place Move
	// commits on disk before transcript handoff completes. Older daemons
	// reject that field via `deny_unknown_fields` and would skip the
	// unresolved Move and lose dispatch-fence ownership.
	// O(1): only compatibility metadata changes; no Move rows are scanned.
	if version < 169 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 169 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (169, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=169;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 170 is compatible: an additive preference table that older
	// readers and writers leave untouched.
	if version < 170 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS quota_preferred_profiles (
                 profile_id TEXT PRIMARY KEY NOT NULL
             );
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (170, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=170;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 171 is compatible: older writers leave this additive table
	// untouched.
	if version < 171 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS guardian_reviews (
    id INTEGER PRIMARY KEY,
    session_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    harness TEXT NOT NULL,
    stage TEXT NOT NULL,
    outcome TEXT NOT NULL,
    stage1_status TEXT NOT NULL,
    stage1_elapsed_ms INTEGER,
    UNIQUE(session_id, request_id)
);
CREATE INDEX IF NOT EXISTS idx_guardian_reviews_harness ON guardian_reviews(harness);
CREATE INDEX IF NOT EXISTS idx_guardian_reviews_created ON guardian_reviews(created_at_ms);
INSERT INTO schema_migrations(version, applied_at) VALUES (171, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
PRAGMA user_version=171;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 172 is compatible: older readers and writers leave the
	// additive mirror table untouched.
	if version < 172 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS session_mirrors (
            session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL,
            capture_ordinal INTEGER NOT NULL,
            published_at TEXT NOT NULL,
            build_dir TEXT NOT NULL,
            manifest_json TEXT NOT NULL
        );
        INSERT INTO schema_migrations(version, applied_at) VALUES (172, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
        PRAGMA user_version=172;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Revision 173 is breaking: once suspend stops writing archives, older
	// daemons would see a mirror-only suspended session as having no
	// checkpoint. The narrow sidecar keeps the seal separate from the large
	// manifest and identifies its generation.
	if version < mirrorSealRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_mirror_seals (
            session_id TEXT PRIMARY KEY REFERENCES session_mirrors(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL
        );
        CREATE TABLE IF NOT EXISTS session_suspend_generations (
            session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL
        );
        UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, mirrorSealRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Revision 174 is compatible: an additive sidecar that records the
	// worker-owned steering state at the projection frontier, so a dead
	// worker's uncertain hold is known without re-deriving its state machine.
	// Older writers leave it untouched; a stale frontier falls back.
	if version < 174 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS session_steering (
                 session_id TEXT PRIMARY KEY REFERENCES materialized_sessions(session_id) ON DELETE CASCADE,
                 through_ordinal INTEGER NOT NULL CHECK(through_ordinal >= 0),
                 through_digest TEXT NOT NULL
                     CHECK(length(through_digest) = 64 AND through_digest NOT GLOB '*[^0-9a-f]*'),
                 steering_json TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (174, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=174;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 175 is compatible: an additive queue of public failure
	// notices that survives worker replacement. Older builds ignore it; the
	// rows remain for a newer build to deliver.
	if version < 175 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE IF NOT EXISTS session_notices (
                 command_id TEXT PRIMARY KEY,
                 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 text TEXT NOT NULL,
                 created_at_ms INTEGER NOT NULL
             ) STRICT;
             CREATE INDEX IF NOT EXISTS session_notices_session
                 ON session_notices(session_id, created_at_ms);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (175, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=175;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: older SubagentRecord and spawn-action readers reject the new
	// provenance JSON field; older work-fact readers also require the removed
	// HEAD subject. No table rewrite or live data scan is needed.
	if version < spawnWorktreeRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;`, spawnWorktreeRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 177 is compatible: old explicit-column writers preserve this column.
	if version < 177 {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			present, err := tableHasColumn(transaction, "turn_review_state", "review_chains")
			if err != nil {
				return err
			}
			addColumn := "ALTER TABLE turn_review_state ADD COLUMN review_chains TEXT;"
			if present {
				addColumn = ""
			}
			if _, err := transaction.Exec(addColumn + `
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (177, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=177;`); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 178 is breaking: older readers cannot complete a history-only suspend intent.
	if version < historyOnlyIntentRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			present, err := tableHasColumn(transaction, "session_suspend_generations", "history_only")
			if err != nil {
				return err
			}
			if !present {
				if _, err := transaction.Exec("ALTER TABLE session_suspend_generations ADD COLUMN history_only INTEGER NOT NULL DEFAULT 0;"); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, historyOnlyIntentRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Revision 179 is breaking relative to floor 178: an older daemon's SQL
	// can mark an attempted row accepted without checking its attempt ID,
	// including after restore supersedes it, suppressing the needed re-offer.
	// This narrow sidecar leaves the large outbox payload layout untouched.
	if version < mailboxAttemptRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS mailbox_delivery_attempts (
            event_key TEXT PRIMARY KEY REFERENCES mailbox_outbox(event_key) ON DELETE CASCADE,
            attempt_id TEXT NOT NULL,
            command_id TEXT NOT NULL,
            uncertain_reason TEXT
        ) STRICT;
        CREATE INDEX IF NOT EXISTS mailbox_delivery_attempts_uncertain ON mailbox_delivery_attempts(uncertain_reason) WHERE uncertain_reason IS NOT NULL;
        UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, mailboxAttemptRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: older readers cannot recover mirror-only Move and Restart intents.
	if version < lifecycleMirrorIntentRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, lifecycleMirrorIntentRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking: older writers can apply pages without checking the generation.
	if version < ProjectionGenerationRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			present, err := tableHasColumn(transaction, "materialized_sessions", "projection_generation")
			if err != nil {
				return err
			}
			if !present {
				if _, err := transaction.Exec("ALTER TABLE materialized_sessions ADD COLUMN projection_generation INTEGER NOT NULL DEFAULT 0;"); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, ProjectionGenerationRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Compatible: nullable metadata; older named-column writers leave it NULL.
	if version < turnSelectionStartRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			present, err := tableHasColumn(transaction, "session_turn_selections", "started_at_ms")
			if err != nil {
				return err
			}
			if !present {
				if _, err := transaction.Exec("ALTER TABLE session_turn_selections ADD COLUMN started_at_ms INTEGER;"); err != nil {
					return err
				}
			}
			if _, err := transaction.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, turnSelectionStartRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Compatible: an additive log table and the trigger that is its only
	// writer. Older daemons neither read nor write the table, their session
	// deletes still cascade into it, and every reader also unions the session
	// row, so a conversation an older daemon recorded only in the row is still
	// recognized. The trigger makes "every value the row ever held is in the
	// log" structural: whatever overwrites a row's native identity — this
	// build, an older daemon, the generic session upsert — logs the value it
	// replaced in the same transaction, so no overwrite can lose it. It
	// guards the insert with NOT EXISTS rather than a conflict clause because
	// an upsert's ABORT policy overrides OR IGNORE inside a trigger: an upsert
	// that replaced an already-logged value would fail with UNIQUE.
	// It fires on either column, so the old pair is logged the moment either
	// one changes, whatever order a writer uses: the resume writer sets the
	// harness in one statement and the identity in another, and a trigger that
	// watched only the identity would see the destination harness already in
	// place and log the source conversation under it. The second statement
	// then adds (destination harness, old identity) as well, which is harmless
	// because native IDs are unique across harnesses: no other harness owns
	// that conversation.
	// Each entry carries `released_seq`, the order the store released
	// conversations in, so a reader can tell which session most recently
	// stopped holding a conversation: backfilled rows sit at 0 and every
	// release takes the next sequence. A conversation released again therefore
	// moves to the newest sequence instead of keeping the one it had. The
	// trigger bumps an existing entry and inserts a missing one in two
	// statements with no conflict clause, because conflict clauses are
	// overridden under an upsert just as OR IGNORE is.
	if version < nativeConversationLogRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_native_conversations(
                session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                harness_kind TEXT NOT NULL,
                native_session_id TEXT NOT NULL,
                released_seq INTEGER NOT NULL,
                PRIMARY KEY(session_id, harness_kind, native_session_id)
            ) WITHOUT ROWID, STRICT;
            CREATE INDEX IF NOT EXISTS session_native_conversations_released_seq
                ON session_native_conversations(released_seq);
            INSERT OR IGNORE INTO session_native_conversations(session_id, harness_kind, native_session_id, released_seq)
                SELECT session_id, harness_kind, native_session_id, 0 FROM sessions WHERE native_session_id IS NOT NULL;
            CREATE TRIGGER IF NOT EXISTS sessions_log_replaced_native_conversation
            AFTER UPDATE OF native_session_id, harness_kind ON sessions
            WHEN OLD.native_session_id IS NOT NULL
              AND (OLD.native_session_id IS NOT NEW.native_session_id
                   OR OLD.harness_kind IS NOT NEW.harness_kind)
            BEGIN
                UPDATE session_native_conversations
                    SET released_seq = (SELECT coalesce(max(released_seq), 0) + 1 FROM session_native_conversations)
                    WHERE session_id = OLD.session_id
                      AND harness_kind = OLD.harness_kind
                      AND native_session_id = OLD.native_session_id;
                INSERT INTO session_native_conversations(session_id, harness_kind, native_session_id, released_seq)
                    SELECT OLD.session_id, OLD.harness_kind, OLD.native_session_id,
                           (SELECT coalesce(max(released_seq), 0) + 1 FROM session_native_conversations)
                    WHERE NOT EXISTS (SELECT 1 FROM session_native_conversations
                        WHERE session_id = OLD.session_id
                          AND harness_kind = OLD.harness_kind
                          AND native_session_id = OLD.native_session_id);
            END;
            INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;`, nativeConversationLogRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking, O(1): closing_consent JSON may contain interrupt, which older
	// daemons reject via deny_unknown_fields during crash recovery.
	if version < interruptConsentRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, interruptConsentRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking, O(1): revision-184 writers can rewind without clearing the result.
	if version < commandResultsRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`ALTER TABLE materialized_sessions ADD COLUMN last_command_result_json TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, commandResultsRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older writers cannot preserve close intent through lifecycle changes.
	if version < closeKindRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`ALTER TABLE sessions ADD COLUMN close_kind TEXT;
            UPDATE sessions SET close_kind = 'suspend' WHERE state = 'destroying' AND (EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id = sessions.session_id) OR (EXISTS(SELECT 1 FROM session_checkpoints WHERE session_id = sessions.session_id) AND NOT EXISTS(SELECT 1 FROM environments WHERE owner_session_id = sessions.session_id AND phase = 'retiring')) OR session_id IN (SELECT child_session_id FROM subagent_sessions WHERE COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) = 1));
            UPDATE sessions SET close_kind = 'close' WHERE state = 'destroying' AND close_kind IS NULL;
            UPDATE sessions SET close_kind = 'close' WHERE state = 'stopped' AND session_id IN (SELECT child_session_id FROM subagent_sessions WHERE COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) = 0);
            UPDATE sessions SET close_kind = 'suspend' WHERE state = 'stopped' AND close_kind IS NULL;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;`, closeKindRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking, O(1): a Windows SSH host's `os` lives in the serialized
	// runtime settings (`environment_workers.runtime_json`), which an older
	// daemon rewrites without it, so the session would then run POSIX commands
	// on a Windows host. No stored row changes.
	if version < windowsSSHTargetRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(
				`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, windowsSSHTargetRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}
	// Breaking, O(1): an older writer's `/clear` and session removal would not
	// delete query subscriptions.
	if version < githubQueryRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`
            CREATE TABLE github_query_subscriptions(id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, owner TEXT NOT NULL, repo TEXT NOT NULL, follow INTEGER NOT NULL, clear_ordinal INTEGER NOT NULL, created_at TEXT NOT NULL, query TEXT NOT NULL) STRICT;
            CREATE INDEX github_query_subscriptions_session ON github_query_subscriptions(session_id);
            CREATE TABLE github_query_requests(session_id TEXT NOT NULL, request_id TEXT NOT NULL, subscription_id INTEGER NOT NULL, PRIMARY KEY(session_id, request_id)) STRICT;
            CREATE TABLE github_query_cancellations(session_id TEXT NOT NULL, subscription_id INTEGER NOT NULL, PRIMARY KEY(session_id, subscription_id)) STRICT;
            CREATE INDEX github_query_subscriptions_repo ON github_query_subscriptions(owner, repo);
            DROP TRIGGER IF EXISTS session_rows_deleted;
            DROP TRIGGER IF EXISTS session_rows_destroyed;
            CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN %[2]s END;
            CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN %[3]s END;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
        `, githubQueryRevision, goneSessionRowsV188SQL("OLD"), goneSessionRowsV188SQL("NEW"))); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older strict mailbox decoders cannot read open-card notices.
	if version < decisionCardsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`
CREATE TABLE decision_cards (
 decision_id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
 status TEXT NOT NULL, created_at_ms INTEGER NOT NULL, change_seq INTEGER NOT NULL, resolved_at_ms INTEGER, proposed_away_period INTEGER,
 response_kind TEXT NOT NULL DEFAULT '', chosen_option_id TEXT NOT NULL DEFAULT '', response_note TEXT NOT NULL DEFAULT '',
 headline TEXT NOT NULL, recommendation TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
 options_json TEXT NOT NULL, evidence_json TEXT NOT NULL DEFAULT '[]', context_qa_json TEXT NOT NULL DEFAULT '[]');
CREATE INDEX idx_decision_cards_open_session ON decision_cards(session_id, created_at_ms DESC) WHERE status = 'open';
CREATE INDEX idx_decision_cards_change_seq ON decision_cards(change_seq);
CREATE INDEX idx_decision_cards_session ON decision_cards(session_id);
-- One row, only ever raised: a card written takes the next number, so a reader
-- holding the last one it saw reads exactly the cards written since, and
-- deleting the newest card cannot make a number come round again.
CREATE TABLE decision_card_sequence (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), seq INTEGER NOT NULL);
INSERT INTO decision_card_sequence (singleton, seq) VALUES (1, 0);
CREATE TABLE decision_card_appends (
 decision_id TEXT NOT NULL REFERENCES decision_cards(decision_id) ON DELETE CASCADE, request_id TEXT NOT NULL,
 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE, created_at_ms INTEGER NOT NULL, append_seq INTEGER NOT NULL,
 evidence_json TEXT NOT NULL DEFAULT '[]', context_qa_json TEXT NOT NULL DEFAULT '[]', PRIMARY KEY(decision_id, request_id), UNIQUE(decision_id, append_seq));
CREATE INDEX idx_decision_card_appends_session ON decision_card_appends(session_id);
DROP TRIGGER IF EXISTS session_rows_deleted;
DROP TRIGGER IF EXISTS session_rows_destroyed;
CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN %[2]s END;
CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN %[3]s END;
UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, decisionCardsRevision, goneSessionRowsV189SQL("OLD"), goneSessionRowsV189SQL("NEW")))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older versions cannot enforce the review gate on card responses.
	if version < reviewCheckinCardsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`
ALTER TABLE decision_cards ADD COLUMN kind TEXT NOT NULL DEFAULT '';
ALTER TABLE decision_cards ADD COLUMN review_root TEXT;
ALTER TABLE decision_cards ADD COLUMN review_round INTEGER;
CREATE UNIQUE INDEX IF NOT EXISTS idx_decision_cards_open_review_gate ON decision_cards(session_id, review_root, review_round) WHERE status = 'open' AND kind = 'review_checkin';
UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, reviewCheckinCardsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: adds one table of report counters, an index over it and
	// triggers that only write that table. Older daemons neither read nor
	// write the table, their writes to the watched tables fire the same
	// triggers (so the counters stay correct whichever build writes), and
	// their deletes of a child cascade into it. The compatibility floor stays
	// where it is. O(1) on the large tables: the triggers add one keyed
	// `UPDATE` per watched write and nothing runs over existing rows except
	// one row per sub-agent child in the new table.
	if version < subagentReportMarksRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(subagentReportMarksSQL() + fmt.Sprintf(`
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, subagentReportMarksRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Older explicit-column writers preserve this nullable watermark.
	if version < agentTextWatermarkRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`ALTER TABLE materialized_sessions ADD COLUMN last_agent_text_at_ms INTEGER;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, agentTextWatermarkRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}
	// Older daemons cannot preserve pin identity through mailbox restoration.
	if version < finishedPinRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`ALTER TABLE mailbox_delivery_state ADD COLUMN pin_id TEXT;
UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, finishedPinRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: a nullable column. An older daemon's explicit-column INSERT
	// leaves it NULL and its SELECT never reads it, so it records and
	// delivers the English text, which every row keeps beside the words. O(1):
	// no existing row is touched.
	if version < sessionNoticeWordsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`ALTER TABLE session_notices ADD COLUMN words TEXT;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, sessionNoticeWordsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: a new narrow table. An older daemon never reads it, and
	// when it writes sessions.last_error the row here no longer names that
	// text, so readers ignore it (a fact counts only while its text is the
	// session's last_error). The backfill is the one reader of the sentences
	// earlier builds wrote: it gives their rows the kind those builds told
	// by prefix. sessions is a small table (one row per session), and the
	// scan reads no blob column.
	if version < sessionFailureFactsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_failure_facts (
    session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    text TEXT NOT NULL
);
INSERT OR REPLACE INTO session_failure_facts(session_id, kind, text)
SELECT session_id, kind, last_error FROM (
    SELECT session_id, last_error, CASE
        WHEN substr(last_error, 1, 29) = 'the suspension did not finish' THEN 'close'
        WHEN substr(last_error, 1, 24) = 'the close did not finish' THEN 'close'
        WHEN substr(last_error, 1, 14) = 'Restart failed' THEN 'restart'
        WHEN substr(last_error, 1, 23) = 'the move did not finish' THEN 'move'
        WHEN substr(last_error, 1, 87) = 'the container upgrade did not finish; its environment and recovery intent were retained' THEN 'container_upgrade'
        WHEN substr(last_error, 1, 30) = 'the destruction did not finish' THEN 'destruction'
        WHEN substr(last_error, 1, 31) = 'deferred target cleanup failed:' THEN 'deferred_cleanup'
    END AS kind
    FROM sessions WHERE last_error IS NOT NULL
) WHERE kind IS NOT NULL;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, sessionFailureFactsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: a nullable column on the narrow table of revision 195,
	// which no older build reads. O(1): no existing row is touched. The
	// session query reads this table whatever the store's revision, so the
	// column is added only where it is missing.
	if version < sessionFailureWordsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "session_failure_facts", "words")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE session_failure_facts ADD COLUMN words TEXT"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(fmt.Sprintf(`
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, sessionFailureWordsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: the new table and suppression marker are ignored by older builds.
	if version < ec2HostReplacementsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "subagent_sessions", "parked_host_loss_suppressed")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE subagent_sessions ADD COLUMN parked_host_loss_suppressed INTEGER NOT NULL DEFAULT 0"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS ec2_host_replacements (
 target_name TEXT PRIMARY KEY, replacement_id TEXT NOT NULL, old_operation TEXT NOT NULL,
 old_instance_id TEXT NOT NULL, region TEXT NOT NULL, account TEXT NOT NULL, aws_profile TEXT,
 completed_new_operation TEXT, current_attempt_index INTEGER NOT NULL DEFAULT 0,
 current_attempt_operation TEXT, current_attempt_disposition TEXT, phase TEXT NOT NULL,
 started_at TEXT NOT NULL, updated_at TEXT NOT NULL, placements_json TEXT NOT NULL,
 sessions_to_resume_json TEXT NOT NULL, resumed_sessions_json TEXT NOT NULL,
 reap_timestamps_json TEXT NOT NULL, last_error TEXT
);
CREATE TRIGGER IF NOT EXISTS clear_parked_host_loss_suppression AFTER UPDATE OF state ON sessions
 WHEN NEW.state != 'lost' BEGIN
 UPDATE subagent_sessions SET parked_host_loss_suppressed=0 WHERE child_session_id=NEW.session_id AND parked_host_loss_suppressed != 0;
END;
INSERT INTO schema_migrations(version, applied_at) VALUES (197, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
PRAGMA user_version=197;`)
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older builds never read or write these additive tables.
	// An older daemon delivers pooled finishes singly, preserving the answers.
	if version < oraclePoolRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS oracle_pool_rounds (
    owner_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    request_id TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    delivered_event_key TEXT,
    PRIMARY KEY (owner_session_id, request_id)
);
CREATE TABLE IF NOT EXISTS oracle_pool_members (
    owner_session_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    choice_json TEXT NOT NULL,
    dispatch_key TEXT NOT NULL UNIQUE,
    child_session_id TEXT,
    outcome_json TEXT,
    PRIMARY KEY (owner_session_id, request_id, ordinal),
    FOREIGN KEY (owner_session_id, request_id) REFERENCES oracle_pool_rounds(owner_session_id, request_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS oracle_pool_rounds_open ON oracle_pool_rounds(owner_session_id) WHERE delivered_event_key IS NULL;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, oraclePoolRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older builds ignore the delivery filter, and the notification
	// observer derives it again from the current cards after startup.
	if version < phoneEligibleRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "push_entries", "phone_eligible")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE push_entries ADD COLUMN phone_eligible INTEGER NOT NULL DEFAULT 0"); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, phoneEligibleRevision)); err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: old builds ignore the additional projection table.
	if version < acceptedCommandsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS materialized_accepted_commands (
                session_id TEXT NOT NULL REFERENCES materialized_sessions(session_id) ON DELETE CASCADE,
                command_id TEXT NOT NULL CHECK(length(trim(command_id)) > 0),
                accepted_ordinal INTEGER NOT NULL CHECK(accepted_ordinal > 0),
                command_digest TEXT NOT NULL,
                terminal_ordinal INTEGER CHECK(terminal_ordinal IS NULL OR terminal_ordinal > 0),
                discarded INTEGER NOT NULL DEFAULT 0 CHECK(discarded IN (0, 1)),
                PRIMARY KEY(session_id, command_id)
            ) STRICT;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, acceptedCommandsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older readers reject the optional harness key inside persisted SubagentChoice JSON (sessions.subagents, sessions.review_json, sessions.oracle_choice, oracle_pool_members.choice_json, subagent_preference.policy, role_assignment_state.snapshot_json).
	if version < harnessScopedChoicesRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "session_turn_selections", "harness_kind")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE session_turn_selections ADD COLUMN harness_kind TEXT"); err != nil {
					return err
				}
			}
			present, err = tableHasColumn(tx, "session_turn_selections", "model_identity")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE session_turn_selections ADD COLUMN model_identity TEXT"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, harnessScopedChoicesRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: the replacement index changes no data or reader contract.
	if version < startupStepsMetadataIndexRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`DROP INDEX startup_steps_session_sequence;
CREATE INDEX startup_steps_session_sequence
                ON startup_steps(session_id, sequence, group_id, phase);
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, startupStepsMetadataIndexRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older builds ignore the additive session_keep_s3 and ec2_keep_s3_bucket_setup tables; the floor stays at 201.
	if version < sessionKeepS3Revision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_keep_s3 (
    session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
    bucket TEXT NOT NULL,
    prefix TEXT NOT NULL,
    region TEXT NOT NULL,
    account TEXT NOT NULL,
    aws_profile TEXT,
    is_default_bucket INTEGER NOT NULL DEFAULT 0,
    manifest_json TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS ec2_keep_s3_bucket_setup (bucket_key TEXT PRIMARY KEY, created_at_ms INTEGER NOT NULL);
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, sessionKeepS3Revision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older builds ignore descendant interrupt intent records.
	if version < descendantInterruptsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS descendant_interrupts (
    child_id TEXT NOT NULL REFERENCES subagent_sessions(child_session_id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL,
    command_id TEXT NOT NULL,
    PRIMARY KEY(child_id, turn_id, command_id)
) STRICT;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, descendantInterruptsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older builds ignore work-complete episodes.
	if version < workCompleteRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_work_complete (
    session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
    state TEXT NOT NULL,
    episode_id TEXT NOT NULL,
    completed_ordinal INTEGER NOT NULL,
    completed_at_ms INTEGER NOT NULL,
    idle_since_ms INTEGER NOT NULL,
    armed_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
) STRICT;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, workCompleteRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older writers name their card columns and ignore review history.
	if version < reviewRunsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "decision_cards", "review_id")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE decision_cards ADD COLUMN review_id TEXT"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS review_runs (
    parent_session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    review_id TEXT NOT NULL,
    root TEXT NOT NULL,
    chain_round INTEGER NOT NULL DEFAULT 0,
    base_commit TEXT,
    head_commit TEXT,
    previous_head TEXT,
    current_tree TEXT,
    stacked TEXT,
    changed_files INTEGER NOT NULL DEFAULT 0,
    changed_lines INTEGER NOT NULL DEFAULT 0,
    verdict TEXT NOT NULL,
    complete INTEGER NOT NULL CHECK(complete IN (0, 1)),
    checkin_armed INTEGER NOT NULL DEFAULT 0 CHECK(checkin_armed IN (0, 1)),
    override_count INTEGER NOT NULL DEFAULT 0,
    overridden_at_ms INTEGER,
    finished_at_ms INTEGER NOT NULL,
    PRIMARY KEY (parent_session_id, review_id, root)
) STRICT;
CREATE INDEX IF NOT EXISTS review_runs_finished_at_ms ON review_runs(finished_at_ms);
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, reviewRunsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older clients ignore question history and existing appends omit this nullable column.
	if version < decisionCardQuestionsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "decision_card_appends", "user_question")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE decision_card_appends ADD COLUMN user_question TEXT"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, decisionCardQuestionsRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older session inserts use the default and named updates preserve the preference.
	if version < workCompleteIgnoredRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "sessions", "work_complete_ignored")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN work_complete_ignored INTEGER NOT NULL DEFAULT 0 CHECK(work_complete_ignored IN (0,1))"); err != nil {
					return err
				}
			}
			_, err = tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, workCompleteIgnoredRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible side tables. Conversation positions seed Activity exactly once.
	if version < activityFrontierRevision {
		if err := migrateActivityFeed(connection); err != nil {
			return err
		}
	}

	// Compatible: adds one table recording Mjolnir's own model calls for
	// attribution. Older readers ignore it and older writers never touch it,
	// so existing rows survive. The compatibility floor stays where it is.
	if version < internalInferenceUsageRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS internal_inference_usage (
                 id INTEGER PRIMARY KEY AUTOINCREMENT,
                 created_at_ms INTEGER NOT NULL,
                 purpose TEXT NOT NULL,
                 profile_id TEXT NOT NULL,
                 model TEXT NOT NULL,
                 session_id TEXT,
                 input_tokens INTEGER NOT NULL DEFAULT 0 CHECK(input_tokens >= 0),
                 output_tokens INTEGER NOT NULL DEFAULT 0 CHECK(output_tokens >= 0),
                 thought_tokens INTEGER NOT NULL DEFAULT 0 CHECK(thought_tokens >= 0),
                 cached_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_read_tokens >= 0),
                 cached_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_write_tokens >= 0),
                 elapsed_ms INTEGER NOT NULL DEFAULT 0 CHECK(elapsed_ms >= 0)
             ) STRICT;
             CREATE INDEX IF NOT EXISTS internal_inference_usage_created
                 ON internal_inference_usage(created_at_ms);
             CREATE INDEX IF NOT EXISTS internal_inference_usage_session
                 ON internal_inference_usage(session_id, profile_id, purpose);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;
             COMMIT;`, internalInferenceUsageRevision)); err != nil {
			return err
		}
	}

	// Older daemons would write to the retired index and miss mutations. Existing
	// transcripts are projected in bounded batches after startup.
	if version < historyStoreRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.Exec(fmt.Sprintf(historyDDL+`
UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, historyStoreRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Before Activity, conversation receipts covered Important only. Preserve
	// that distinction for workers reconnecting after upgrade.
	if version < activityLegacyRevision {
		if err := migrateLegacyActivityReceipts(connection); err != nil {
			return err
		}
	}
	if version < activityResponsesRevision {
		if err := migrateActivityResponses(connection); err != nil {
			return err
		}
	}
	// Compatible. Previous writers also maintain pending work through the
	// triggers and foreign key, and both stored detail formats are unchanged.
	if version < toolDetailPendingRevision {
		if err := migratePendingToolDetails(connection); err != nil {
			return err
		}
	}

	// Older writers would replace the build without updating its manifest digest.
	if version < mirrorManifestRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		present, err := tableHasColumn(tx, "session_mirrors", "manifest_sha256")
		if err != nil {
			return err
		}
		if !present {
			// NULL keeps the inline manifest authoritative without scanning old rows.
			if _, err := tx.Exec("ALTER TABLE session_mirrors ADD COLUMN manifest_sha256 TEXT"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, mirrorManifestRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	if version < priorityRedesignRevision {
		if err := migratePriorityRedesign(connection); err != nil {
			return err
		}
	}

	if version < activityDismissedRepliesRevision {
		if err := migrateActivityDismissedReplies(connection); err != nil {
			return err
		}
	}

	// Compatible: it changes nothing. A store may already hold any of the three
	// migrations below from a build that numbered them 218 to 220. Each one can
	// run again.
	for revision := max(version, activityDismissedRepliesRevision) + 1; revision <= ambiguousRevision; revision++ {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;
             COMMIT;`, revision)); err != nil {
			return err
		}
	}

	// Compatible: a new table beside session_turn_usage, which keeps its rows
	// and its meaning. An older build ignores the table; it only counts each
	// quiet turn as a started turn without a completion report, because it
	// sees the turn's selection. Like every accounting row, these outlive the
	// session: nothing deletes the session_contexts row they reference.
	if version < quietTurnUsageRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS session_quiet_turn_usage (
                 session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                 command_id TEXT NOT NULL,
                 completed_ordinal INTEGER NOT NULL,
                 body TEXT NOT NULL,
                 PRIMARY KEY(session_id, command_id)
             ) STRICT;
             CREATE INDEX IF NOT EXISTS session_quiet_turn_usage_completed_time
                 ON session_quiet_turn_usage(json_extract(body, '$.completed_at_ms'), session_id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;
             COMMIT;`, quietTurnUsageRevision)); err != nil {
			return err
		}
	}

	if version < unfinishedTurnsRevision {
		if err := migrateUnfinishedTurns(connection); err != nil {
			return err
		}
	}

	// Compatible: older daemons leave the column NULL, which recovery reads as
	// a wake that recorded no source, and they ignore a value they find.
	if version < parkedSourceRevision {
		if err := migrateParkedSource(connection); err != nil {
			return err
		}
	}

	// Compatible: a nullable column. An older daemon never reads it, and when
	// it changes the questions beside it the words stay behind: words count
	// only while they say the question's text in English. O(1): no existing
	// row is touched.
	if version < elicitationWordsRevision {
		if err := migrateElicitationWords(connection); err != nil {
			return err
		}
	}

	// Compatible: older writers ignore these independent rows even when destroying sessions.
	if version < pendingTreeRemovalsRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS pending_tree_removals (
                 path TEXT PRIMARY KEY,
                 recorded_at INTEGER NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;
             COMMIT;`, pendingTreeRemovalsRevision)); err != nil {
			return err
		}
	}

	// Compatible: two nullable columns. An older daemon never reads them. A
	// device it enrolls has no language and an alert it writes has no words,
	// and both then read in English. O(1): no existing row is touched.
	if version < notificationWordsRevision {
		if err := migrateNotificationWords(connection); err != nil {
			return err
		}
	}

	// Compatible: termination evidence survives session deletion by older writers.
	if version < ec2TerminatedOperationsRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS ec2_terminated_operations (
                 operation TEXT PRIMARY KEY,
                 instance_id TEXT NOT NULL,
                 region TEXT NOT NULL,
                 account TEXT NOT NULL,
                 target_name TEXT NOT NULL,
                 recorded_at TEXT NOT NULL
             , replacement_fenced INTEGER NOT NULL DEFAULT 0) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;
             COMMIT;`, ec2TerminatedOperationsRevision)); err != nil {
			return err
		}
	}

	// Compatible: one nullable column. An older daemon's session saves name
	// their columns and keep it; a session it adopts has no guess recorded.
	// O(1): no existing row is touched.
	if version < adoptedWorkspaceGuessRevision {
		if err := migrateAdoptedWorkspaceGuess(connection); err != nil {
			return err
		}
	}

	// Compatible: older writers omit the defaulted column and preserve it on enrichment.
	if version < ec2ReplacementFencedRevision {
		if err := migrateEc2ReplacementFenced(connection); err != nil {
			return err
		}
	}

	// Compatible: rows of the narrow table of revision 195 with a kind older
	// builds do not name, which they read as any other failure; they still
	// tell the archive refusal by its words. The backfill is the one reader
	// of those words: it gives the refusal earlier builds wrote its kind,
	// unless a fact already belongs to that text. sessions is a small table
	// (one row per session), and the scan reads no blob column.
	if version < archiveRecoveryFailureRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.Exec(fmt.Sprintf(`INSERT INTO session_failure_facts(session_id, kind, text)
SELECT session_id, 'archive_recovery', last_error FROM sessions s
WHERE substr(last_error, 1, 55) = 'Archive kept this session and its recovery data because'
  AND NOT EXISTS (SELECT 1 FROM session_failure_facts f WHERE f.session_id = s.session_id AND f.text IS s.last_error)
ON CONFLICT(session_id) DO UPDATE SET kind = excluded.kind, text = excluded.text, words = NULL;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, archiveRecoveryFailureRevision))
			if err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: a nullable column. An older daemon never reads it, and the
	// only rows that have it are refused prompts, which are settled: no
	// writer of an older build changes their error. Their English error stays
	// as it was. O(1): no existing row is touched.
	if version < startupRefusalWordsRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			present, err := tableHasColumn(tx, "startup_steps", "error_words")
			if err != nil {
				return err
			}
			if !present {
				if _, err := tx.Exec("ALTER TABLE startup_steps ADD COLUMN error_words TEXT"); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, startupRefusalWordsRevision)); err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: the index changes only an access path. Older builds do not
	// name it, and SQLite maintains it on their writes.
	if version < unplacedWorkersIndexRevision {
		if err := func() error {
			tx, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.Exec(fmt.Sprintf(`CREATE INDEX IF NOT EXISTS environment_workers_unplaced
    ON environment_workers(kind, target_template_id) WHERE machine_id IS NULL;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, unplacedWorkersIndexRevision)); err != nil {
				return err
			}
			return tx.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: older readers and writers already accept credential-free Git URLs in these fields.
	if version < projectOriginCredentialsRevision {
		if err := migrateProjectOriginCredentials(connection); err != nil {
			return err
		}
	}

	// Breaking: older daemons strictly decode session_moves.operation_json
	// and would treat a Move containing refusal as absent. O(1) metadata
	// change only, since older rows already decode without the field.
	if version < moveRefusalRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, moveRefusalRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Compatible: `text` keeps the prompt as written, which recall puts back,
	// so older readers read the same rows. A nullable `drawn_text` holds the
	// prompt as drawn where that differs, and the search index now reads the
	// VIRTUAL generated column `search_text`, COALESCE(drawn_text, text): a
	// visible word with a colour code or a bidirectional mark inside it is
	// found. An older build's insert lists its columns and leaves `drawn_text`
	// NULL, so it is indexed as written, as before; its deletes and destroys
	// fire the same triggers. Older builds read and write no other column and
	// never name the index's column. `prompt_history` holds only top-level
	// prompts, so reading it once to fill `drawn_text` and rebuilding the
	// index, as revision 116 did, is short.
	if version < promptHistoryDrawnRevision {
		if err := migratePromptHistoryDrawn(connection); err != nil {
			return err
		}
	}

	// Compatible: older session writers name columns, preserving nullable
	// placement_loss. Their worker state updates also fire the clearing trigger.
	// An older daemon does not clear it when a save releases the target
	// (replaceTargetsWithParent), so at worst the loss stays until the next
	// Resume reaches a worker. Sessions that failed for a missing target
	// before this revision stay NULL until Resume or a new observation
	// (#3213): their fault history cannot tell a lost target from a worker's
	// harness fault without reading their whole event history.
	if version < placementLossRevision {
		if err := migratePlacementLoss(connection); err != nil {
			return err
		}
	}

	// Compatible: a value revision 236 already defines, given to Lost
	// sessions that a build before it marked for a missing target. Their
	// failure fact says so while its text is still last_error; nothing else
	// in their row does. A Lost session has no live checkout, so the value
	// changes only that the daemon may discard the record, which that fact
	// already allowed. Error sessions carry no such fact (#3213). sessions and
	// session_failure_facts hold one row per session.
	if version < lostPlacementLossRevision {
		if err := migrateLostPlacementLoss(connection); err != nil {
			return err
		}
	}

	// Compatible: older builds name their columns in every INSERT and SELECT
	// of materialized_accepted_commands, so they ignore the new nullable column
	// and leave it NULL (kind unknown) on the rows they write. The migration
	// gives the kind to the shell commands and /clears still open at the
	// upgrade (see migrateAcceptedCommandKind).
	if version < acceptedCommandKindRevision {
		if err := migrateAcceptedCommandKind(connection); err != nil {
			return err
		}
	}

	// Compatible: the four nullable columns are projection bookkeeping that
	// older builds neither read nor name. Each ordinal is trusted only at the
	// frontier whose digest it records, and an older daemon advances the
	// frontier without restamping them, so after it a reader counts every
	// event through the frontier, as before this revision. O(1) DDL; the
	// rows from before it read the same way.
	if version < harnessTouchRevision {
		if err := migrateHarnessTouch(connection); err != nil {
			return err
		}
	}

	// Compatible: older builds neither read nor name the new table. Its row
	// counts only for the generation it names, and an older daemon publishes
	// a newer generation without one, so that generation reads as before this
	// revision: as the harness and profile the session names. The mirrors
	// from before it take the session's harness and profile now, which is
	// what every reader used for them until now (see migrateMirrorCapture).
	if version < mirrorCaptureRevision {
		if err := migrateMirrorCapture(connection); err != nil {
			return err
		}
	}

	// Compatible: older writers ignore this table. The next writer that
	// publishes a generation advances it even after an older writer ran.
	if version < writerGenerationRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS writer_generation (
            singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
            generation INTEGER NOT NULL CHECK(generation > 0)
        ) STRICT;
        INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, writerGenerationRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Older daemons can replace a worker without updating its launch provider.
	// A staged profile alone does not tell us which provider was launched.
	if version < launchedAwsProviderRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, table := range []string{"sessions", "worker_restart_intents"} {
			if has, err := tableHasColumn(tx, table, "launched_aws_provider"); err != nil {
				return err
			} else if !has {
				if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN launched_aws_provider TEXT"); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;`, launchedAwsProviderRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Compatible: older writers omit the column. Only BeginSessionDestroy
	// records intent, since existing session state cannot establish it.
	if version < destroyStartedRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		present, err := tableHasColumn(tx, "sessions", "destroy_started")
		if err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN destroy_started INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, destroyStartedRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Breaking, O(1): an older daemon would ignore a durable cancellation
	// and continue the suspend during recovery.
	if version < closingCancelRevision {
		if err := func() error {
			transaction, err := connection.BeginWith(TransactionImmediate)
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
             PRAGMA user_version=%[1]d;`, closingCancelRevision)); err != nil {
				return err
			}
			return transaction.Commit()
		}(); err != nil {
			return err
		}
	}

	// Breaking: older writers drop unconfirmed_resize when rewriting
	// target_runtime_json, losing track of an unresolved container resize.
	if version < unconfirmedResizeRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, unconfirmedResizeRevision)); err != nil {
			return err
		}
	}

	// Compatible, O(1). Older daemons ignore pending EC2 destroys.
	if version < ec2DestroyRequestsRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS ec2_destroy_requests (
             operation TEXT PRIMARY KEY,
             target_name TEXT NOT NULL,
             requested_at TEXT NOT NULL
         ) STRICT;
         INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, ec2DestroyRequestsRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Breaking, O(1): a card's evidence may now hold image blocks, which an
	// older strict reader cannot decode, so it could not read any open card.
	// The trigger drops a card's image copies when the card closes.
	if version < decisionArtifactsRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS decision_artifacts (
             artifact_id TEXT PRIMARY KEY,
             decision_id TEXT NOT NULL REFERENCES decision_cards(decision_id) ON DELETE CASCADE,
             source_path TEXT NOT NULL,
             status TEXT NOT NULL,
             error TEXT NOT NULL DEFAULT '',
             mime_type TEXT NOT NULL DEFAULT '',
             width INTEGER NOT NULL DEFAULT 0,
             height INTEGER NOT NULL DEFAULT 0,
             created_at_ms INTEGER NOT NULL,
             bytes BLOB
         ) STRICT;
         CREATE INDEX IF NOT EXISTS idx_decision_artifacts_decision ON decision_artifacts(decision_id);
         CREATE TRIGGER IF NOT EXISTS decision_artifacts_card_closed AFTER UPDATE OF status ON decision_cards
             WHEN NEW.status <> 'open'
             BEGIN DELETE FROM decision_artifacts WHERE decision_id = NEW.decision_id; END;
         UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, decisionArtifactsRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Compatible. Triggers track even older writers' inserts. Only look up
	// historical events for currently pending requests during upgrade.
	if version < pendingFormRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS pending_form_raises (
 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
 request_id TEXT NOT NULL,
 seq INTEGER NOT NULL,
 recorded_at_ms INTEGER NOT NULL,
 PRIMARY KEY(session_id, request_id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS pending_form_event AFTER INSERT ON api_events
WHEN json_extract(NEW.body,'$.type') IN ('input_required','input_resolved')
BEGIN
 DELETE FROM pending_form_raises
 WHERE session_id=NEW.session_id AND request_id=json_extract(NEW.body,'$.data.elicitation_id')
 AND json_extract(NEW.body,'$.type')='input_resolved' AND json_type(NEW.body,'$.data.elicitation_id')='text';
 INSERT INTO pending_form_raises
 SELECT NEW.session_id,json_extract(NEW.body,'$.data.request.id'),NEW.seq,NEW.recorded_at_ms
 WHERE json_extract(NEW.body,'$.type')='input_required' AND json_type(NEW.body,'$.data.request.id')='text'
 ON CONFLICT DO NOTHING;
END;
INSERT OR IGNORE INTO pending_form_raises
SELECT s.session_id,json_extract(q.value,'$.id'),e.seq,e.recorded_at_ms
FROM materialized_sessions s INDEXED BY materialized_sessions_pending_elicitations
CROSS JOIN json_each(s.pending_elicitations_json) q
CROSS JOIN api_events e
WHERE s.pending_elicitations_json != '[]' AND e.seq=(
 SELECT seq FROM api_events WHERE session_id=s.session_id
 AND json_extract(body,'$.type')='input_required'
 AND json_extract(body,'$.data.request.id')=json_extract(q.value,'$.id')
 AND seq>COALESCE((SELECT MAX(seq) FROM api_events WHERE session_id=s.session_id
 AND json_extract(body,'$.type')='input_resolved'
 AND json_extract(body,'$.data.elicitation_id')=json_extract(q.value,'$.id')),0)
 ORDER BY seq LIMIT 1);
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, pendingFormRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Compatible. SQLite maintains the index for older writers too.
	if version < finishReportIndexRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            CREATE INDEX IF NOT EXISTS mailbox_finish_child
                ON mailbox_outbox(`+finishChildExpression+`, target_session_id)
                WHERE substr(event_key,1,18) = 'subagent-finished-' COLLATE NOCASE;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, finishReportIndexRevision)); err != nil {
			return err
		}
	}

	// Breaking: older closing_consent writers discard rollback_reason.
	if version < rollbackReasonRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, rollbackReasonRevision)); err != nil {
			return err
		}
	}

	// Breaking: older closing_consent writers discard source_state.
	if version < sourceStateRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, sourceStateRevision)); err != nil {
			return err
		}
	}

	// Breaking: a session with an accepted retained Resume repair sits in
	// Error with its retained target, a state an older daemon can repair,
	// cancel or re-enter without settling the row, and a later daemon would
	// replay the stale repair (and its DiscardQueue) over newer prompts.
	if version < resumeIntentRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            CREATE TABLE IF NOT EXISTS session_resume_intents (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                operation_id TEXT NOT NULL,
                phase TEXT NOT NULL,
                binding_environment_id TEXT NOT NULL,
                origin TEXT NOT NULL,
                reopened_kept INTEGER NOT NULL CHECK(reopened_kept IN (0, 1)),
                request_json TEXT NOT NULL,
                checkout_swap_boot_id TEXT,
                created_at TEXT NOT NULL,
                updated_at TEXT NOT NULL
            ) STRICT;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, resumeIntentRevision)); err != nil {
			return err
		}
	}
	// Compatible: older readers select error alone. Older writers name their
	// three columns, so a REPLACE clears stale words. Readers use words only
	// while their English matches error.
	if version < configResultWordsRevision {
		if err := migrateConfigResultWords(connection); err != nil {
			return err
		}
	}

	// Breaking: older daemons strictly decode session_moves.operation_json and
	// would treat a Move carrying started work as absent.
	if version < carriedCommandsRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, carriedCommandsRevision)); err != nil {
			return err
		}
	}
	// Breaking: older daemons strictly decode session_moves.operation_json
	// and would treat a login recovery Move, which records the failed turn
	// it carries, as absent. O(1) metadata change only, since older rows
	// already decode without the field.
	if version < loginRecoveryMoveRevision {
		if _, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at)
                VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
            PRAGMA user_version=%[1]d;
            COMMIT;`, loginRecoveryMoveRevision)); err != nil {
			return err
		}
	}

	// Breaking: older daemons strictly decode session_moves.operation_json
	// and would reject a granted Move key that records its machine.
	// The nullable snapshot cache column is O(1) metadata;
	// existing rows keep NULL, since nothing records their machine.
	if version < snapshotMachineRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		present, err := tableHasColumn(tx, "host_snapshot_cache", "machine_id")
		if err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE host_snapshot_cache ADD COLUMN machine_id TEXT"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`UPDATE schema_compatibility SET minimum_compatible_version = %[1]d WHERE singleton = 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, snapshotMachineRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Compatible: older daemons leave this independent table untouched.
	// A command outlives Destroy, so the stored session ID
	// deliberately has no cascading foreign key.
	if version < createCommandRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_create_commands (
			command_id TEXT PRIMARY KEY NOT NULL,
			request_digest TEXT NOT NULL,
			session_id TEXT NOT NULL
		) WITHOUT ROWID;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, createCommandRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	// Compatible: an older daemon's inserts name their columns, so the default
	// fills the new one, and it never reads the marker (a missing session still
	// reads as destroyed there). The marker says the session left this instance
	// by workspace export rather than by Destroy.
	if version < exportedCreateCommandRevision {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		present, err := tableHasColumn(tx, "session_create_commands", "exported")
		if err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE session_create_commands ADD COLUMN exported INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, exportedCreateCommandRevision)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	var recorded sql.NullInt64
	if err := connection.QueryRow("SELECT max(version) FROM schema_migrations").Scan(&recorded); err != nil {
		return err
	}
	if !recorded.Valid || recorded.Int64 != schemaVersion {
		ledger := "None"
		if recorded.Valid {
			ledger = fmt.Sprintf("Some(%d)", recorded.Int64)
		}
		return fmt.Errorf("Mjolnir database migration ledger %s does not match schema %d", ledger, schemaVersion)
	}
	if tuning != nil {
		if err := tuning.finish(); err != nil {
			return err
		}
	}
	if version < schemaVersion {
		slog.Info("database migrations applied",
			"from_revision", version,
			"to_revision", schemaVersion,
			"elapsed_ms", uint64(time.Since(started).Milliseconds()))
	}
	return nil
}

// The triggers and the one-time backfill must agree on eligibility. Change
// this predicate only with a new migration replacing the stored triggers.
const toolDetailInline = `%[1]s.settled = 1 AND %[1]s.detail_offset IS NULL
 AND %[1]s.item_kind IN ('tool', 'terminal_output')`
const toolDetailEligible = toolDetailInline + ` AND octet_length(%[1]s.body_json) > 4096`

func migratePendingToolDetails(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// A saved item may change with the same timestamps and ordinals, or be
	// removed and reinserted. AUTOINCREMENT keeps a retired ID retired even
	// when the last pending entry disappears.
	if _, err := tx.Exec(fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS tool_detail_pending (
 pending_id INTEGER PRIMARY KEY AUTOINCREMENT,
 session_id TEXT NOT NULL, stable_id TEXT NOT NULL, position INTEGER NOT NULL,
 update_ordinal INTEGER NOT NULL, item_kind TEXT NOT NULL,
 UNIQUE(session_id, stable_id),
 FOREIGN KEY(session_id, stable_id) REFERENCES materialized_transcript_items(session_id, stable_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS tool_detail_pending_position ON tool_detail_pending(session_id, position, stable_id);

CREATE TRIGGER IF NOT EXISTS tool_detail_insert AFTER INSERT ON materialized_transcript_items
WHEN %[1]s BEGIN
 INSERT INTO tool_detail_pending(session_id, stable_id, position, update_ordinal, item_kind)
 VALUES(NEW.session_id, NEW.stable_id, NEW.position, NEW.update_ordinal, NEW.item_kind);
END;
CREATE TRIGGER IF NOT EXISTS tool_detail_update AFTER UPDATE ON materialized_transcript_items
WHEN (%[2]s) OR (%[1]s) BEGIN
 DELETE FROM tool_detail_pending WHERE session_id=OLD.session_id AND stable_id=OLD.stable_id;
 INSERT INTO tool_detail_pending(session_id, stable_id, position, update_ordinal, item_kind)
 SELECT NEW.session_id, NEW.stable_id, NEW.position, NEW.update_ordinal, NEW.item_kind WHERE %[1]s;
END;

CREATE TABLE IF NOT EXISTS tool_detail_backfill (
 singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
 session_id TEXT NOT NULL, stable_id TEXT NOT NULL
) STRICT;
INSERT OR IGNORE INTO tool_detail_backfill
 SELECT 1, session_id, stable_id FROM materialized_transcript_items
 ORDER BY session_id DESC, stable_id DESC LIMIT 1;
INSERT INTO schema_migrations(version, applied_at) VALUES (%[3]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[3]d;`, fmt.Sprintf(toolDetailEligible, "NEW"), fmt.Sprintf(toolDetailInline, "OLD"), toolDetailPendingRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// goneSessionRowsV130SQL is the trigger body migration 130 installs to
// remove a gone session's rows. gone is `OLD` or `NEW`.
//
// A watch the session created keeps going with no creator while another
// live session is interested in the item, and a creator-less watch the
// session was following is deleted with its last follower. The
// classification rows are deleted last because the follower tests read them.
func goneSessionRowsV130SQL(gone string) string {
	id := gone + ".session_id"
	watches := `DELETE FROM github_watch_items
        WHERE (creator_session_id = ` + id + ` OR (creator_session_id IS NULL AND EXISTS
            (SELECT 1 FROM github_watch_classifications f WHERE f.owner = github_watch_items.owner
             AND f.repo = github_watch_items.repo AND f.number = github_watch_items.number AND f.session_id = ` + id + `)))
        AND NOT EXISTS (SELECT 1 FROM github_watch_classifications c JOIN sessions s ON s.session_id = c.session_id
            WHERE c.owner = github_watch_items.owner AND c.repo = github_watch_items.repo
            AND c.number = github_watch_items.number AND c.interested = 1 AND c.created = 0
            AND c.session_id <> ` + id + ` AND s.state <> 'destroyed-with-data-loss');
        UPDATE github_watch_items SET creator_session_id = NULL WHERE creator_session_id = ` + id + `;`
	return `DELETE FROM mailbox_outbox WHERE target_session_id = ` + id + `;
             ` + watches + `
             DELETE FROM github_watch_classifications WHERE session_id = ` + id + `;
             DELETE FROM github_watch_classification_failures WHERE session_id = ` + id + `;`
}

// goneSessionRowsV167SQL is the trigger body migration 167 installs to
// remove a gone session's rows. gone is `OLD` or `NEW`.
func goneSessionRowsV167SQL(gone string) string {
	id := gone + ".session_id"
	return `DELETE FROM mailbox_outbox WHERE target_session_id = ` + id + `;
        DELETE FROM github_watch_subscriptions WHERE session_id = ` + id + `;
        DELETE FROM github_watch_self_actions WHERE session_id = ` + id + `;
        DELETE FROM github_watch_tool_cursors WHERE session_id = ` + id + `;
        DELETE FROM github_watch_items WHERE NOT EXISTS (SELECT 1 FROM github_watch_subscriptions s WHERE s.owner = github_watch_items.owner AND s.repo = github_watch_items.repo AND s.number = github_watch_items.number);`
}

// goneSessionRowsV188SQL adds the session's GitHub query subscriptions, their
// requests and cancellation records to the rows a gone session leaves behind
// (revision 188).
func goneSessionRowsV188SQL(gone string) string {
	return goneSessionRowsV167SQL(gone) + ` DELETE FROM github_query_subscriptions WHERE session_id = ` + gone + `.session_id;
         DELETE FROM github_query_cancellations WHERE session_id = ` + gone + `.session_id;
         DELETE FROM github_query_requests WHERE session_id = ` + gone + `.session_id;`
}

// goneSessionRowsV189SQL removes decision cards when a session disappears.
func goneSessionRowsV189SQL(gone string) string {
	return goneSessionRowsV188SQL(gone) + ` DELETE FROM decision_card_appends WHERE session_id = ` + gone + `.session_id;
 DELETE FROM decision_cards WHERE session_id = ` + gone + `.session_id;`
}

// migratePlacementLoss is revision 236: sessions record a confirmed missing
// target, and a worker state clears it.
func migratePlacementLoss(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "sessions", "placement_loss")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN placement_loss TEXT"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS clear_placement_loss
        AFTER UPDATE OF state ON sessions
        WHEN NEW.placement_loss IS NOT NULL AND NEW.state IN ('running', 'disconnected', 'checkpointing', 'parked')
        BEGIN
            UPDATE sessions SET placement_loss=NULL WHERE session_id=NEW.session_id;
        END;
        INSERT INTO schema_migrations(version, applied_at)
            VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, placementLossRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateLostPlacementLoss is revision 237: a Lost session whose current
// failure fact records a missing target records it as its placement loss.
func migrateLostPlacementLoss(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf(`UPDATE sessions SET placement_loss='%[2]s'
        WHERE state='lost' AND placement_loss IS NULL
          AND EXISTS (SELECT 1 FROM session_failure_facts f WHERE f.session_id=sessions.session_id
              AND f.kind='%[2]s' AND sessions.last_error IS NOT NULL AND f.text = sessions.last_error);
        INSERT INTO schema_migrations(version, applied_at)
            VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, lostPlacementLossRevision, core.SessionFailureTargetMissing)); err != nil {
		return err
	}
	return tx.Commit()
}

// acceptedCommandKindKeyedRows pairs the kinds whose acceptance leaves a
// transcript row keyed by the command ID with the prefix of that row's stable
// ID. Only a command's CommandQueued projection writes such a row, so for
// these two kinds the row is exact evidence of the kind.
var acceptedCommandKindKeyedRows = []struct {
	prefix string
	kind   core.RelayCommandKind
}{
	{core.UserShellItemPrefix, core.RelayCommandKindRunUserShell},
	{core.ClearContextQueuedItemPrefix, core.RelayCommandKindClearContext},
}

// backfillOpenAcceptedCommandKindSQL gives the kind to a row that is still
// open. A settled row is never read for its kind, so it stays NULL; the
// lookup is a primary-key seek of materialized_transcript_items.
const backfillOpenAcceptedCommandKindSQL = `UPDATE materialized_accepted_commands SET command_kind = ?1
 WHERE discarded = 0 AND terminal_ordinal IS NULL AND command_kind IS NULL
 AND EXISTS (SELECT 1 FROM materialized_transcript_items t
  WHERE t.session_id = materialized_accepted_commands.session_id
  AND t.stable_id = ?2 || materialized_accepted_commands.command_id)`

// migrateAcceptedCommandKind is revision 238: an accepted command row records
// the kind of command it accepted. A mirror restore settles the open control
// commands of the kinds it knows, so the migration gives the kind to the rows
// still open at the upgrade where the transcript says exactly what they are:
// a shell command and a /clear each keep a row keyed by their command ID.
// The other control kinds leave no such row, so an open one stays NULL (kind
// not known, never settled) by design, as does every settled or discarded
// row. Re-running it changes only rows with no kind.
func migrateAcceptedCommandKind(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "materialized_accepted_commands", "command_kind")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE materialized_accepted_commands ADD COLUMN command_kind TEXT"); err != nil {
			return err
		}
	}
	for _, keyed := range acceptedCommandKindKeyedRows {
		if _, err := tx.Exec(backfillOpenAcceptedCommandKindSQL, string(keyed.kind), keyed.prefix); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, acceptedCommandKindRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateHarnessTouch is revision 239: materialized_sessions records the
// ordinal of the last projected event that may have reached the harness
// (harnessTouchAt). A store from before it never told those events apart, so
// its rows record none, and every event through their frontier counts.
func migrateHarnessTouch(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, column := range []string{
		"harness_touch_ordinal INTEGER", "harness_touch_digest TEXT",
		"harness_touch_base_ordinal INTEGER", "harness_touch_base_digest TEXT",
	} {
		name, _, _ := strings.Cut(column, " ")
		present, err := tableHasColumn(tx, "materialized_sessions", name)
		if err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE materialized_sessions ADD COLUMN " + column); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, harnessTouchRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateMirrorCapture is revision 240: session_mirror_captures records the
// harness and profile under which the session published its mirror
// generation, the ones whose worker wrote its native history. A mirror from
// before it gets the session's harness and profile at the upgrade: readers
// assumed them until now, and recording them keeps a later change of the
// session's profile from changing the mirror's. O(sessions) on narrow rows.
func migrateMirrorCapture(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS session_mirror_captures (
            session_id TEXT PRIMARY KEY REFERENCES session_mirrors(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL,
            harness_kind TEXT NOT NULL,
            profile_id TEXT NOT NULL
        );
        INSERT OR IGNORE INTO session_mirror_captures(session_id, generation, harness_kind, profile_id)
            SELECT m.session_id, m.generation, s.harness_kind, s.last_profile
            FROM session_mirrors m JOIN sessions s ON s.session_id=m.session_id;
        INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;`, mirrorCaptureRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateAdoptedWorkspaceGuess is revision 228: sessions keep the workspace
// path that their adoption guessed.
func migrateAdoptedWorkspaceGuess(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "sessions", "adopted_workspace_guess")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN adopted_workspace_guess TEXT"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, adoptedWorkspaceGuessRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateEc2ReplacementFenced(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	present, err := tableHasColumn(tx, "ec2_terminated_operations", "replacement_fenced")
	if err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec("ALTER TABLE ec2_terminated_operations ADD COLUMN replacement_fenced INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	ops, err := liveReleasedEc2Operations(tx, "")
	if err != nil {
		return err
	}
	for _, op := range ops {
		if err := markEc2ReplacementFenced(tx, op); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at)
             VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
         PRAGMA user_version=%[1]d;`, ec2ReplacementFencedRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateGithubWatchFollowers is migration 130: a PR watch may have no
// creator, and records its latest lifecycle event.
//
// A watch row now exists for every PR with at least one interested session,
// including PRs another account opened (merge batches). SQLite cannot drop
// `NOT NULL`, so the table is rebuilt with a nullable `creator_session_id`
// and four `lifecycle_*` columns: the most recent lifecycle event's base
// key, serialized `MailboxEventBody` (recipient `Creator`), causing GitHub
// login and timestamp. A session that is classified after the event was
// committed reads them to be told. The session-row triggers name this table,
// and SQLite refuses to rename a table while a trigger names a missing one,
// so they are dropped first and recreated afterwards. Every PR that already
// has an interested session and no watch gets a creator-less one, whose
// cursors start at the second of the migration (GitHub's timestamps have no
// finer precision, and an event in that second must still compare as not
// earlier), so a PR a session was told about before the upgrade reports what
// happens next without replaying its history. Revision 121's rule changes in
// one way: a watch loses its creator, and is deleted only when no live
// interested session remains.
func migrateGithubWatchFollowers(connection *Connection) error {
	transaction, err := connection.Begin()
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	deleted := goneSessionRowsV130SQL("OLD")
	destroyed := goneSessionRowsV130SQL("NEW")
	if _, err := transaction.Exec(`DROP TRIGGER IF EXISTS session_rows_deleted;
         DROP TRIGGER IF EXISTS session_rows_destroyed;
         DROP TRIGGER IF EXISTS github_watch_items_live_creator;
         CREATE TABLE github_watch_items_v130 (
             owner TEXT NOT NULL,
             repo TEXT NOT NULL,
             number INTEGER NOT NULL,
             creator_session_id TEXT,
             kind TEXT NOT NULL CHECK(kind IN ('issue', 'pull_request')),
             title TEXT NOT NULL,
             url TEXT NOT NULL,
             created_at TEXT NOT NULL,
             timeline_at TEXT NOT NULL DEFAULT '',
             timeline_id INTEGER NOT NULL DEFAULT 0,
             review_comments_at TEXT NOT NULL DEFAULT '',
             review_comments_id INTEGER NOT NULL DEFAULT 0,
             processed_at TEXT NOT NULL DEFAULT '',
             lifecycle_event_key TEXT,
             lifecycle_event_json TEXT CHECK(lifecycle_event_json IS NULL OR json_valid(lifecycle_event_json)),
             lifecycle_at TEXT,
             PRIMARY KEY(owner, repo, number)
         ) STRICT;
         INSERT INTO github_watch_items_v130(owner, repo, number, creator_session_id, kind,
                 title, url, created_at, timeline_at, timeline_id, review_comments_at,
                 review_comments_id, processed_at)
             SELECT owner, repo, number, creator_session_id, kind, title, url, created_at,
                    timeline_at, timeline_id, review_comments_at, review_comments_id, processed_at
             FROM github_watch_items;
         DROP TABLE github_watch_items;
         ALTER TABLE github_watch_items_v130 RENAME TO github_watch_items;
         CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN
             ` + deleted + `
         END;
         CREATE TRIGGER session_rows_destroyed
             AFTER UPDATE OF state ON sessions
             WHEN NEW.state = 'destroyed-with-data-loss' BEGIN
             ` + destroyed + `
         END;
         CREATE TRIGGER github_watch_items_live_creator
             BEFORE INSERT ON github_watch_items
             WHEN NEW.creator_session_id IS NOT NULL
              AND NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.creator_session_id AND state <> 'destroyed-with-data-loss')
             BEGIN SELECT RAISE(IGNORE); END;
         INSERT INTO github_watch_items(owner, repo, number, creator_session_id, kind, title, url,
                 created_at, timeline_at, timeline_id, review_comments_at, review_comments_id, processed_at)
             SELECT owner, repo, number, NULL, kind, title, url, MIN(created_at),
                    strftime('%Y-%m-%dT%H:%M:%SZ','now'), 0,
                    strftime('%Y-%m-%dT%H:%M:%SZ','now'), 0,
                    strftime('%Y-%m-%dT%H:%M:%SZ','now')
             FROM github_watch_classifications c
             WHERE kind = 'pull_request' AND interested = 1 AND created = 0
               AND NOT EXISTS (SELECT 1 FROM github_watch_items w
                               WHERE w.owner = c.owner AND w.repo = c.repo AND w.number = c.number)
             GROUP BY owner, repo, number;
         UPDATE schema_compatibility SET minimum_compatible_version = 130 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at)
             VALUES (130, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
         PRAGMA user_version = 130;`); err != nil {
		return err
	}
	return transaction.Commit()
}

// schemaWithoutForeignKeys runs migration with foreign key enforcement off,
// as the table rebuilds need, and turns it back on whatever happened.
// migrationContext and restoreContext are the messages Rust's anyhow
// context gives each failure; an empty migrationContext adds none.
func schemaWithoutForeignKeys(connection *Connection, migrationContext string, restoreContext string, migration func() error) error {
	if _, err := connection.Exec("PRAGMA foreign_keys = OFF;"); err != nil {
		return err
	}
	migrated := migration()
	_, restored := connection.Exec("PRAGMA foreign_keys = ON;")
	if migrated != nil {
		if migrationContext == "" {
			return migrated
		}
		return fmt.Errorf("%s: %w", migrationContext, migrated)
	}
	if restored != nil {
		return fmt.Errorf("%s: %w", restoreContext, restored)
	}
	return nil
}

// schemaForeignKeysHold is `!has_foreign_key_violation_for_tables(..)`:
// no foreign key of rebuiltTables, or of a table referencing one, is
// violated.
func schemaForeignKeysHold(transaction *Transaction, rebuiltTables ...string) (bool, error) {
	violated, err := hasForeignKeyViolationForTables(transaction, rebuiltTables)
	return !violated, err
}

// migrateHostBareTargetKind is revision 163: it moves evolving target-kind
// checks into Rust decoding.
func migrateHostBareTargetKind(connection *Connection) (err error) {
	if _, err := connection.Exec("PRAGMA foreign_keys = OFF;"); err != nil {
		return err
	}
	defer func() {
		if _, restoreErr := connection.Exec("PRAGMA foreign_keys = ON;"); restoreErr != nil {
			slog.Error("failed to restore foreign key enforcement", "error", restoreErr)
		}
	}()
	transaction, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	if _, err := transaction.Exec(`CREATE TABLE session_targets_v163 (
             session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
             kind TEXT NOT NULL, host TEXT, resource_id TEXT, address TEXT, workspace BLOB,
             worker_id TEXT, workspace_storage TEXT, borrowed_from TEXT, machine_id TEXT,
             data_root BLOB
         ) STRICT;
         INSERT INTO session_targets_v163(session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,machine_id)
             SELECT session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,machine_id FROM session_targets;
         DROP TABLE session_targets;
         ALTER TABLE session_targets_v163 RENAME TO session_targets;
         CREATE TABLE environment_workers_v163 (
             lease_id TEXT PRIMARY KEY,
             environment_id TEXT NOT NULL REFERENCES environments(environment_id) ON DELETE CASCADE,
             worker_session_id TEXT NOT NULL, kind TEXT NOT NULL, host TEXT, resource_id TEXT,
             address TEXT, workspace BLOB, worker_id TEXT, workspace_storage TEXT, borrowed_from TEXT,
             target_template_id TEXT NOT NULL, machine_id TEXT, data_root BLOB,
             runtime_json TEXT CHECK(runtime_json IS NULL OR json_valid(runtime_json))
         ) STRICT;
         INSERT INTO environment_workers_v163(lease_id,environment_id,worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id)
             SELECT lease_id,environment_id,worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id FROM environment_workers;
         DROP TABLE environment_workers;
         ALTER TABLE environment_workers_v163 RENAME TO environment_workers;
         CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);
         CREATE INDEX environment_workers_environment ON environment_workers(environment_id, worker_session_id, lease_id);`); err != nil {
		return err
	}
	if hold, err := schemaForeignKeysHold(transaction, "session_targets", "environment_workers"); err != nil {
		return err
	} else if !hold {
		return errors.New("foreign key violation in host-bare migration")
	}
	if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 163 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at) VALUES (163, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version=163;`); err != nil {
		return err
	}
	return transaction.Commit()
}

// migrateNitroTargetKind is migration 124: admit `'ssh-nitro'` in the
// target-kind constraints of `session_targets` and `environment_workers`.
//
// SQLite cannot widen a CHECK in place, so each table is rebuilt. Foreign
// keys are off while it happens: `environments.target_lease_id` references
// `environment_workers` with `ON DELETE SET NULL`, and dropping the old table
// with enforcement on would clear every environment's lease. The revision-98
// and revision-122 definitions are not edited; this rebuild is the new
// revision that supersedes them.
func migrateNitroTargetKind(connection *Connection) error {
	const kinds = `'local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro'`
	return schemaWithoutForeignKeys(connection,
		"migrate the target-kind constraints for Nitro sandboxes",
		"restore foreign key enforcement after the Nitro target-kind migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			if _, err := transaction.Exec(`CREATE TABLE session_targets_v124 (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 kind TEXT NOT NULL CHECK(kind IN (` + kinds + `)),
                 host TEXT,
                 resource_id TEXT,
                 address TEXT,
                 workspace BLOB,
                 worker_id TEXT,
                 workspace_storage TEXT,
                 borrowed_from TEXT,
                 CHECK(
                     (kind = 'local-bare' AND workspace IS NOT NULL
                      AND host IS NULL AND resource_id IS NULL AND address IS NULL AND worker_id IS NULL)
                  OR (kind IN ('local-podman','local-docker','apple-container') AND resource_id IS NOT NULL
                      AND host IS NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                  OR (kind = 'aws-ec2' AND resource_id IS NOT NULL
                      AND host IS NULL AND workspace IS NULL AND worker_id IS NULL)
                  OR (kind = 'ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL
                      AND resource_id IS NULL AND address IS NULL)
                  OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL
                      AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                 )
             ) STRICT;
             INSERT INTO session_targets_v124(session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from)
                 SELECT session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from
                 FROM session_targets;
             DROP TABLE session_targets;
             ALTER TABLE session_targets_v124 RENAME TO session_targets;
             CREATE TABLE environment_workers_v124 (
                 lease_id TEXT PRIMARY KEY,
                 environment_id TEXT NOT NULL REFERENCES environments(environment_id) ON DELETE CASCADE,
                 worker_session_id TEXT NOT NULL,
                 kind TEXT NOT NULL CHECK(kind IN (` + kinds + `)),
                 host TEXT,
                 resource_id TEXT,
                 address TEXT,
                 workspace BLOB,
                 worker_id TEXT,
                 workspace_storage TEXT,
                 borrowed_from TEXT,
                 target_template_id TEXT NOT NULL,
                 runtime_json TEXT CHECK(runtime_json IS NULL OR json_valid(runtime_json)),
                 CHECK((kind='local-bare' AND workspace IS NOT NULL)
                     OR (kind='ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL)
                     OR (kind IN ('local-podman','local-docker','apple-container','aws-ec2') AND resource_id IS NOT NULL)
                     OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL))
             ) STRICT;
             INSERT INTO environment_workers_v124(lease_id, environment_id, worker_session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, target_template_id, runtime_json)
                 SELECT lease_id, environment_id, worker_session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, target_template_id, runtime_json
                 FROM environment_workers;
             DROP TABLE environment_workers;
             ALTER TABLE environment_workers_v124 RENAME TO environment_workers;
             CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);`); err != nil {
				return err
			}
			if hold, err := schemaForeignKeysHold(transaction, "session_targets", "environment_workers"); err != nil {
				return err
			} else if !hold {
				return errors.New("foreign key violation in the Nitro target-kind migration")
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 124
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (124, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 124;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

// migrateParkedSessionState is migration 53: rebuild `sessions` so its
// `state` constraint admits `'parked'`. SQLite cannot alter a CHECK
// constraint, so the table is copied into one declared with the new
// constraint, the way migration 32 (`migrate_zcode_harness_kind`) did. The
// table's own stored definition is edited, so every column later migrations
// added is kept as it is. A store whose constraint already admits the value
// is only stamped.
func migrateParkedSessionState(connection *Connection) error {
	const before = "'stopped','lost',"
	const after = "'stopped','parked','lost',"
	return schemaWithoutForeignKeys(connection,
		"migrate the sessions state constraint for parked sub-agents",
		"restore foreign key enforcement after the parked-state migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			var sql string
			if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='sessions'`).Scan(&sql); err != nil {
				return err
			}
			_, definition, found := strings.Cut(sql, "(")
			if !found {
				return errors.New("missing sessions table definition")
			}
			if !strings.Contains(definition, after) {
				if strings.Count(definition, before) != 1 {
					return errors.New("unexpected sessions state constraint")
				}
				definition = strings.ReplaceAll(definition, before, after)
				objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name='sessions'
                     AND type IN ('index','trigger') AND sql IS NOT NULL`)
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(`CREATE TABLE sessions_parked_v53 (` + definition + `;
                 INSERT INTO sessions_parked_v53 SELECT * FROM sessions;
                 DROP TABLE sessions;
                 ALTER TABLE sessions_parked_v53 RENAME TO sessions;`); err != nil {
					return err
				}
				for _, object := range objects {
					if _, err := transaction.Exec(object); err != nil {
						return err
					}
				}
				if hold, err := schemaForeignKeysHold(transaction, "sessions"); err != nil {
					return err
				} else if !hold {
					return errors.New("foreign key violation in the parked-state migration")
				}
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 53
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (53, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 53;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

// migrateOpencodeHarnessKind is migration 74: admit `'opencode'` in the
// harness-kind constraints of `sessions` and `hidden_native_sessions`, the
// way migrations 27 (Muse) and 32 (ZCode) admitted their kinds. SQLite
// cannot widen a CHECK constraint in place, so each table is rebuilt from
// its stored definition, which keeps every column and trigger later
// migrations added.
//
// Breaking: older daemons skip a session whose harness they do not know when
// loading state, and their next full state save deletes it.
func migrateOpencodeHarnessKind(connection *Connection) error {
	return schemaWithoutForeignKeys(connection,
		"migrate OpenCode harness constraints",
		"restore foreign key enforcement after OpenCode migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			for _, table := range []string{"sessions", "hidden_native_sessions"} {
				var sql string
				if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1`, table).Scan(&sql); err != nil {
					return err
				}
				_, definition, found := strings.Cut(sql, "(")
				if !found {
					return errors.New("missing harness table definition")
				}
				// Later revisions append values after OpenCode, so recognize the
				// value rather than requiring it to remain the final CHECK member.
				if strings.Contains(definition, "'opencode'") {
					continue
				}
				if !strings.Contains(definition, "'zcode')") {
					return fmt.Errorf("unexpected %s harness constraint", table)
				}
				definition = strings.ReplaceAll(definition, "'zcode')", "'zcode','opencode')")
				objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL`, table)
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(`CREATE TABLE ` + table + `_opencode_v74 (` + definition + `;
                 INSERT INTO ` + table + `_opencode_v74 SELECT * FROM ` + table + `;
                 DROP TABLE ` + table + `;
                 ALTER TABLE ` + table + `_opencode_v74 RENAME TO ` + table + `;`); err != nil {
					return err
				}
				for _, object := range objects {
					if _, err := transaction.Exec(object); err != nil {
						return err
					}
				}
			}
			if hold, err := schemaForeignKeysHold(transaction, "sessions", "hidden_native_sessions"); err != nil {
				return err
			} else if !hold {
				return errors.New("foreign key violation in OpenCode migration")
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 74
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (74, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 74;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

// migrateMimoHarnessKind is migration 90: admit `'mimo'` in the
// harness-kind constraints of `sessions` and `hidden_native_sessions`.
//
// Breaking: older daemons do not understand the new harness value, and the
// current load/save model can discard a session they cannot represent. The
// compatibility floor therefore rises to this revision.
func migrateMimoHarnessKind(connection *Connection) error {
	return schemaWithoutForeignKeys(connection,
		"migrate MiMo Code harness constraints",
		"restore foreign key enforcement after MiMo Code migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			for _, table := range []string{"sessions", "hidden_native_sessions"} {
				var sql string
				if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1`, table).Scan(&sql); err != nil {
					return err
				}
				_, definition, found := strings.Cut(sql, "(")
				if !found {
					return errors.New("missing harness table definition")
				}
				// Later revisions append values after MiMo Code, so recognize the
				// value rather than requiring it to remain the final CHECK member.
				if strings.Contains(definition, "'mimo'") {
					continue
				}
				if !strings.Contains(definition, "'opencode')") {
					return fmt.Errorf("unexpected %s harness constraint", table)
				}
				definition = strings.ReplaceAll(definition, "'opencode')", "'opencode','mimo')")
				objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL`, table)
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(`CREATE TABLE ` + table + `_mimo_v90 (` + definition + `;
                 INSERT INTO ` + table + `_mimo_v90 SELECT * FROM ` + table + `;
                 DROP TABLE ` + table + `;
                 ALTER TABLE ` + table + `_mimo_v90 RENAME TO ` + table + `;`); err != nil {
					return err
				}
				for _, object := range objects {
					if _, err := transaction.Exec(object); err != nil {
						return err
					}
				}
			}
			if hold, err := schemaForeignKeysHold(transaction, "sessions", "hidden_native_sessions"); err != nil {
				return err
			} else if !hold {
				return errors.New("foreign key violation in MiMo Code migration")
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 90
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (90, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 90;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

// admitHarnessKind admits added in the harness-kind constraints of
// `sessions` and `hidden_native_sessions`, after previous, the value the
// constraint currently ends with, and records revision as a breaking
// migration.
//
// SQLite cannot alter a CHECK constraint, so each table is rebuilt from its
// stored definition, keeping every shipped column, index and trigger. A
// table that already admits added is left alone.
func admitHarnessKind(connection *Connection, previous string, added string, revisionNumber int64) error {
	revision := strconv.FormatInt(revisionNumber, 10)
	return schemaWithoutForeignKeys(connection,
		"",
		"restore foreign key enforcement after a harness-kind migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			for _, table := range []string{"sessions", "hidden_native_sessions"} {
				var sql string
				if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1`, table).Scan(&sql); err != nil {
					return err
				}
				_, definition, found := strings.Cut(sql, "(")
				if !found {
					return errors.New("missing harness table definition")
				}
				if strings.Contains(definition, "'"+added+"'") {
					continue
				}
				last := "'" + previous + "')"
				if strings.Count(definition, last) != 1 {
					return fmt.Errorf("unexpected %s harness constraint", table)
				}
				definition = strings.ReplaceAll(definition, last, "'"+previous+"','"+added+"')")
				objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL`, table)
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(`CREATE TABLE ` + table + `_` + added + `_v` + revision + ` (` + definition + `;
                 INSERT INTO ` + table + `_` + added + `_v` + revision + ` SELECT * FROM ` + table + `;
                 DROP TABLE ` + table + `;
                 ALTER TABLE ` + table + `_` + added + `_v` + revision + ` RENAME TO ` + table + `;`); err != nil {
					return err
				}
				for _, object := range objects {
					if _, err := transaction.Exec(object); err != nil {
						return err
					}
				}
			}
			if hold, err := schemaForeignKeysHold(transaction, "sessions", "hidden_native_sessions"); err != nil {
				return err
			} else if !hold {
				return fmt.Errorf("foreign key violation while admitting harness %s", added)
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = ` + revision + `
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (` + revision + `, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = ` + revision + `;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

func removeHarnessConstraints(connection *Connection) error {
	var legacyAlterTable bool
	if err := connection.QueryRow("PRAGMA legacy_alter_table").Scan(&legacyAlterTable); err != nil {
		return err
	}
	if _, err := connection.Exec("PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;"); err != nil {
		return err
	}
	migrated := func() error {
		transaction, err := connection.Begin()
		if err != nil {
			return err
		}
		defer transaction.Rollback()
		for _, table := range []string{"sessions", "hidden_native_sessions"} {
			var sql string
			if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1`, table).Scan(&sql); err != nil {
				return err
			}
			_, definition, found := strings.Cut(sql, "(")
			if !found {
				return errors.New("missing harness table definition")
			}
			start := strings.Index(definition, " CHECK(harness_kind IN (")
			if start < 0 {
				continue
			}
			length := strings.Index(definition[start:], "))")
			if length < 0 {
				return errors.New("unterminated harness constraint")
			}
			end := start + length + 2
			definition = definition[:start] + definition[end:]
			objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL`, table)
			if err != nil {
				return err
			}
			if _, err := transaction.Exec(`CREATE TABLE ` + table + `_unconstrained_v126 (` + definition + `;
                 INSERT INTO ` + table + `_unconstrained_v126 SELECT * FROM ` + table + `;
                 DROP TABLE ` + table + `;
                 ALTER TABLE ` + table + `_unconstrained_v126 RENAME TO ` + table + `;`); err != nil {
				return err
			}
			for _, object := range objects {
				if _, err := transaction.Exec(object); err != nil {
					return err
				}
			}
		}
		if hold, err := schemaForeignKeysHold(transaction, "sessions", "hidden_native_sessions"); err != nil {
			return err
		} else if !hold {
			return errors.New("foreign key violation while removing harness constraints")
		}
		if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 126
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (126, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 126;`); err != nil {
			return err
		}
		return transaction.Commit()
	}()
	_, restored := connection.Exec("PRAGMA foreign_keys = ON;")
	restoredAlter := "PRAGMA legacy_alter_table = 0"
	if legacyAlterTable {
		restoredAlter = "PRAGMA legacy_alter_table = 1"
	}
	_, restoredAlterErr := connection.Exec(restoredAlter)
	if migrated != nil {
		return migrated
	}
	if restoredAlterErr != nil {
		return fmt.Errorf("restore table rename behavior after harness migration: %w", restoredAlterErr)
	}
	if restored != nil {
		return fmt.Errorf("restore foreign key enforcement after a harness-kind migration: %w", restored)
	}
	return nil
}

// migrateStartupCleanupState rebuilds from the stored definition so every
// shipped column and trigger survives.
func migrateStartupCleanupState(connection *Connection) error {
	const before = "'stopped','parked','lost',"
	const after = "'stopped','parked','startup-cleanup','lost',"
	return schemaWithoutForeignKeys(connection,
		"migrate the sessions state constraint for failed startup cleanup",
		"restore foreign key enforcement after the startup-cleanup migration",
		func() error {
			transaction, err := connection.Begin()
			if err != nil {
				return err
			}
			defer transaction.Rollback()
			var sql string
			if err := transaction.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='sessions'`).Scan(&sql); err != nil {
				return err
			}
			_, definition, found := strings.Cut(sql, "(")
			if !found {
				return errors.New("missing sessions table definition")
			}
			if !strings.Contains(definition, after) {
				if strings.Count(definition, before) != 1 {
					return errors.New("unexpected sessions state constraint")
				}
				definition = strings.ReplaceAll(definition, before, after)
				objects, err := schemaObjects(transaction, `SELECT sql FROM sqlite_schema WHERE tbl_name='sessions'
                     AND type IN ('index','trigger') AND sql IS NOT NULL`)
				if err != nil {
					return err
				}
				if _, err := transaction.Exec(`CREATE TABLE sessions_startup_cleanup_v68 (` + definition + `;
                 INSERT INTO sessions_startup_cleanup_v68 SELECT * FROM sessions;
                 DROP TABLE sessions;
                 ALTER TABLE sessions_startup_cleanup_v68 RENAME TO sessions;`); err != nil {
					return err
				}
				for _, object := range objects {
					if _, err := transaction.Exec(object); err != nil {
						return err
					}
				}
				if hold, err := schemaForeignKeysHold(transaction, "sessions"); err != nil {
					return err
				} else if !hold {
					return errors.New("foreign key violation in the startup-cleanup migration")
				}
			}
			if _, err := transaction.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 68
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (68, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 68;`); err != nil {
				return err
			}
			return transaction.Commit()
		})
}

func migrateTurnOutcomeSchema(connection *Connection) error {
	tx, err := connection.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrateTurnOutcomes(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE schema_compatibility SET minimum_compatible_version = 82 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at)
             VALUES (82, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version = 82;`); err != nil {
		return err
	}
	return tx.Commit()
}

// createBaselineSchema creates an empty store at baselineSchemaVersion in one
// immediate transaction, returning the revision the store now has. The
// revision is read again under the write lock, so a second process that
// raced to create the same store finds it already created and reports the
// version it observes.
func createBaselineSchema(connection *Connection) (int64, error) {
	if _, err := connection.Exec("BEGIN IMMEDIATE;"); err != nil {
		return 0, err
	}
	var created int64
	err := func() error {
		var version int64
		if err := connection.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version != 0 {
			created = version
			return nil
		}
		if _, err := connection.Exec(baselineSQL); err != nil {
			return err
		}
		if _, err := connection.Exec(`INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, ?1)`, baselineMinimumCompatibleVersion); err != nil {
			return err
		}
		// Record the revisions the baseline contains, matching the ledger a
		// store that traversed the ladder has. Diagnostics, downgrade fixtures,
		// and the migration tests all read this history.
		if _, err := connection.Exec(`WITH RECURSIVE revisions(version) AS (
                 SELECT ?1
                 UNION ALL
                 SELECT version + 1 FROM revisions WHERE version < ?2
             )
             INSERT INTO schema_migrations(version, applied_at)
             SELECT version, strftime('%Y-%m-%dT%H:%M:%fZ', 'now') FROM revisions`, legacyBaselineSchemaVersion, baselineSchemaVersion); err != nil {
			return err
		}
		if _, err := connection.Exec(fmt.Sprintf("PRAGMA user_version = %d", baselineSchemaVersion)); err != nil {
			return err
		}
		created = baselineSchemaVersion
		return nil
	}()
	if err == nil {
		if _, err := connection.Exec("COMMIT;"); err != nil {
			return 0, fmt.Errorf("commit baseline database schema: %w", err)
		}
		return created, nil
	}
	if _, rollback := connection.Exec("ROLLBACK;"); rollback != nil {
		slog.Warn("could not roll back a failed baseline schema", "rollback", rollback)
	}
	return 0, fmt.Errorf("create baseline database schema: %w", err)
}

const historyDDL = `
CREATE TABLE IF NOT EXISTS history_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS history_sessions (
    session_id        TEXT PRIMARY KEY,
    source            TEXT NOT NULL,          -- validated in Go: 'mjolnir' | 'native' | 'legacy_wiki'
    backfill_state    TEXT NOT NULL DEFAULT 'complete', -- 'complete' | 'partial' | 'damaged' | 'unreadable'
    backfill_pos INTEGER NOT NULL DEFAULT 0,
    backfill_key TEXT NOT NULL DEFAULT '',
    tool              TEXT NOT NULL,
    harness           TEXT NOT NULL DEFAULT '',
    root_key          TEXT NOT NULL DEFAULT '', -- typed discovery root for native polling
    source_key        TEXT NOT NULL DEFAULT '',
    change_token      TEXT NOT NULL DEFAULT '',
    source_mtime      INTEGER NOT NULL DEFAULT 0,
    source_size       INTEGER NOT NULL DEFAULT 0,
    profile           TEXT NOT NULL DEFAULT '',
    target            TEXT NOT NULL DEFAULT '',
    native_id         TEXT NOT NULL DEFAULT '',
    clear_pos         INTEGER NOT NULL DEFAULT 0,
    sort_at_ms        INTEGER NOT NULL DEFAULT 0, -- session creation time, fixed on first insert
    started_at_ms     INTEGER,                -- nullable Unix ms (55 legacy rows have NULL started)
    ended_at_ms       INTEGER,                -- nullable Unix ms
    archived_at_ms    INTEGER,                -- NULL while live/stopped or present native file
    project           TEXT NOT NULL DEFAULT '',
    title             TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS idx_history_sessions_sort
    ON history_sessions(sort_at_ms DESC, session_id DESC);
CREATE INDEX IF NOT EXISTS idx_history_sessions_project
    ON history_sessions(project, started_at_ms DESC, session_id DESC);
CREATE INDEX IF NOT EXISTS idx_history_sessions_native
    ON history_sessions(harness, native_id) WHERE native_id <> '';
CREATE INDEX IF NOT EXISTS idx_history_sessions_source
    ON history_sessions(source, root_key, source_key) WHERE source_key <> '';

CREATE TABLE IF NOT EXISTS history_messages (
    id            INTEGER PRIMARY KEY,
    session_id    TEXT NOT NULL REFERENCES history_sessions(session_id) ON DELETE CASCADE,
    item_key      TEXT NOT NULL,              -- stable_id (or part-suffixed / native / legacy key)
    sort_pos      INTEGER NOT NULL,           -- materialized position or native/legacy ordinal
    role          TEXT NOT NULL,              -- validated in Go: 'user' | 'assistant' | 'tool'
    created_at_ms INTEGER,
    text          TEXT NOT NULL,              -- large payload column LAST
    UNIQUE(session_id, item_key)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_history_messages_order
    ON history_messages(session_id, sort_pos, item_key);
CREATE INDEX IF NOT EXISTS idx_history_messages_role_order
    ON history_messages(session_id, role, sort_pos, item_key);

CREATE VIRTUAL TABLE IF NOT EXISTS history_messages_fts USING fts5(
    text,
    content='history_messages',
    content_rowid='id',
    tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS history_messages_ai AFTER INSERT ON history_messages BEGIN
    INSERT INTO history_messages_fts(rowid, text) VALUES (new.id, new.text);
END;
CREATE TRIGGER IF NOT EXISTS history_messages_ad AFTER DELETE ON history_messages BEGIN
    INSERT INTO history_messages_fts(history_messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;
CREATE TRIGGER IF NOT EXISTS history_messages_au AFTER UPDATE OF text ON history_messages
WHEN OLD.text IS NOT NEW.text BEGIN
    INSERT INTO history_messages_fts(history_messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
    INSERT INTO history_messages_fts(rowid, text) VALUES (new.id, new.text);
END;

CREATE TABLE IF NOT EXISTS history_actions (
    action_key      TEXT PRIMARY KEY,         -- immutable, colon-free URL-safe key (survives destroy)
    session_id      TEXT NOT NULL REFERENCES history_sessions(session_id) ON DELETE CASCADE,
    message_id      INTEGER NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE,
    stable_id       TEXT NOT NULL DEFAULT '', -- links warm managed rows to materialized_transcript_items
    tool_name       TEXT NOT NULL,
    status          TEXT NOT NULL,            -- validated in Go: 'completed' | 'failed' | 'unsettled'
    is_error        INTEGER NOT NULL DEFAULT 0,
    exit_code       INTEGER,
    signal          TEXT NOT NULL DEFAULT '',
    duration_ms     INTEGER,
    started_at_ms   INTEGER,                 -- native records may omit the timestamp
    command_preview TEXT NOT NULL DEFAULT '', -- large/variable payload columns LAST
    error_snippet   TEXT NOT NULL DEFAULT '',
    params_json     TEXT                      -- NULL for ordinary calls; full redacted JSON params for spawn_* calls
) STRICT;

CREATE INDEX IF NOT EXISTS idx_history_actions_session
    ON history_actions(session_id, started_at_ms DESC, action_key DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_history_actions_message
    ON history_actions(message_id);
CREATE INDEX IF NOT EXISTS idx_history_actions_started
    ON history_actions(started_at_ms DESC, action_key DESC);
CREATE INDEX IF NOT EXISTS idx_history_actions_tool
    ON history_actions(tool_name, started_at_ms DESC, action_key DESC);

CREATE TABLE IF NOT EXISTS history_native_ownership (
    harness    TEXT NOT NULL,                 -- normalized via core.NativeIdentityKey (muse-native -> muse)
    native_id  TEXT NOT NULL,
    session_id TEXT NOT NULL,                 -- owning Mjolnir session_id (top-level or child)
    PRIMARY KEY (harness, native_id)
) STRICT;

`

func migratePriorityRedesign(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, col := range []struct{ table, name, definition string }{
		{"sessions", "decisions_discarded_through_ordinal", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "decisions_epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"session_work_complete", "reply_id", "TEXT NOT NULL DEFAULT ''"},
	} {
		has, e := tableHasColumn(tx, col.table, col.name)
		if e != nil {
			return e
		}
		if !has {
			if _, e = tx.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.definition); e != nil {
				return e
			}
		}
	}
	rows, err := tx.Query("SELECT s.session_id,s.archived,EXISTS(SELECT 1 FROM session_suspend_generations g WHERE g.session_id=s.session_id AND g.generation>0) FROM sessions s WHERE s.archived=1 OR s.state='stopped'")
	if err != nil {
		return err
	}
	type candidate struct {
		id       string
		archived bool
		pinned   bool
	}
	var candidates []candidate
	for rows.Next() {
		var v candidate
		if err = rows.Scan(&v.id, &v.archived, &v.pinned); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Compute per-session answer watermarks (including already-dismissed historical
	// answers) in a single pass over activity_feed_entries so upgrade stays O(A + S).
	answerOrdinals := map[string]uint64{}
	if len(candidates) > 0 {
		arows, err := tx.Query(`SELECT json_extract(entry_json,'$.session_id'), max(CAST(json_extract(entry_json,'$.completion.completed_ordinal') AS INTEGER))
			FROM activity_feed_entries
			WHERE json_extract(entry_json,'$.completion.relevance.answer')=1
				AND json_extract(entry_json,'$.session_id') IS NOT NULL
				AND json_extract(entry_json,'$.completion.completed_ordinal') IS NOT NULL
			GROUP BY json_extract(entry_json,'$.session_id')`)
		if err != nil {
			return err
		}
		for arows.Next() {
			var sid string
			var ord int64
			if err = arows.Scan(&sid, &ord); err != nil {
				arows.Close()
				return err
			}
			if ord > 0 {
				answerOrdinals[sid] = uint64(ord)
			}
		}
		err = arows.Err()
		arows.Close()
		if err != nil {
			return err
		}
	}
	nowMs := core.EpochMillis()
	for _, v := range candidates {
		if !v.archived {
			moving, e := moveRetainsStoppedSessionWith(tx, v.id, v.pinned)
			if e != nil {
				return e
			}
			if moving {
				if err := PreserveOpenWorkCompleteOnTemporaryStopInTx(tx, v.id, nowMs); err != nil {
					return err
				}
				continue
			}
		}
		ord := answerOrdinals[v.id]
		if _, _, err = discardSessionDecisionsInTx(tx, v.id, nowMs, &ord); err != nil {
			return err
		}
	}
	_, err = tx.Exec(fmt.Sprintf("INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now')); PRAGMA user_version=%[1]d;", priorityRedesignRevision))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// migrateConfigResultWords adds api_config_results.words unless the store
// already has it, so a store whose recorded revision was set back still
// migrates.
func migrateConfigResultWords(c *Connection) error {
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	has, err := tableHasColumn(tx, "api_config_results", "words")
	if err != nil {
		return err
	}
	if !has {
		if _, err = tx.Exec("ALTER TABLE api_config_results ADD COLUMN words TEXT"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(fmt.Sprintf("INSERT INTO schema_migrations(version,applied_at) VALUES (%[1]d,strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now')); PRAGMA user_version=%[1]d;", configResultWordsRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateProjectOriginCredentials(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, snapshot := range []struct{ table, column string }{
		{"sessions", "project_json"},
		{"project_catalog", "snapshot_json"},
		{"project_aliases", "snapshot_json"},
	} {
		table, column := snapshot.table, snapshot.column
		// A URL with credentials has an '@' in its authority.
		rows, err := tx.Query(fmt.Sprintf("SELECT rowid,%[1]s FROM %[2]s WHERE %[1]s IS NOT NULL AND instr(%[1]s, '@') > 0", column, table))
		if err != nil {
			return err
		}
		updates := map[int64]string{}
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return err
			}
			clean, err := redactProjectOrigins(raw)
			if err != nil {
				rows.Close()
				return fmt.Errorf("redact %s row %d: %w", table, id, err)
			}
			if clean != raw {
				updates[id] = clean
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for id, clean := range updates {
			if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s=? WHERE rowid=?", table, column), clean, id); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, projectOriginCredentialsRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// redactProjectOrigins removes URL credentials from a stored project
// snapshot: its accepted network sources, with the rule resolvers now apply,
// and its repositories' configured sources, with the rule configuration
// loading now applies, so both stay equal to what this build records. The
// rest of the snapshot is kept as stored.
func redactProjectOrigins(raw string) (string, error) {
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		return "", err
	}
	changed := false
	if data, ok := snapshot["network_sources"]; ok {
		var sources map[string]core.NetworkGitSource
		if err := json.Unmarshal(data, &sources); err != nil {
			return "", err
		}
		redacted := false
		redact := func(url string) string {
			clean := core.RedactOriginCredentials(url)
			redacted = redacted || clean != url
			return clean
		}
		for id, source := range sources {
			source.FetchURL = redact(source.FetchURL)
			for i, url := range source.PushURLs {
				source.PushURLs[i] = redact(url)
			}
			sources[id] = source
		}
		if redacted {
			encoded, err := databaseMarshalJSON(sources)
			if err != nil {
				return "", err
			}
			snapshot["network_sources"], changed = encoded, true
		}
	}
	if data, ok := snapshot["bundle"]; ok {
		encoded, redacted, err := redactBundleSources(data)
		if err != nil {
			return "", err
		}
		if redacted {
			snapshot["bundle"], changed = encoded, true
		}
	}
	if !changed {
		return raw, nil
	}
	encoded, err := databaseMarshalJSON(snapshot)
	return string(encoded), err
}

// redactBundleSources is a stored bundle with core.ProjectSource's
// credential removal applied to each repository's `github` source.
func redactBundleSources(data json.RawMessage) (json.RawMessage, bool, error) {
	var bundle map[string]json.RawMessage
	if err := json.Unmarshal(data, &bundle); err != nil {
		return nil, false, err
	}
	stored, ok := bundle["repositories"]
	if !ok {
		return data, false, nil
	}
	var repositories []map[string]json.RawMessage
	if err := json.Unmarshal(stored, &repositories); err != nil {
		return nil, false, err
	}
	changed := false
	for _, repository := range repositories {
		var source *string
		if err := json.Unmarshal(repository["github"], &source); err != nil || source == nil {
			continue
		}
		clean, stripped, err := core.ProjectSource(*source, core.ShorthandAllowed)
		if err != nil || !stripped {
			continue
		}
		encoded, err := databaseMarshalJSON(clean)
		if err != nil {
			return nil, false, err
		}
		repository["github"], changed = encoded, true
	}
	if !changed {
		return data, false, nil
	}
	encoded, err := databaseMarshalJSON(repositories)
	if err != nil {
		return nil, false, err
	}
	bundle["repositories"] = encoded
	encoded, err = databaseMarshalJSON(bundle)
	return encoded, true, err
}

// migratePromptHistoryDrawn fills `drawn_text` for stored prompts and
// rebuilds the prompt search index over `search_text`.
func migratePromptHistoryDrawn(connection *Connection) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if present, err := tableHasColumn(tx, "prompt_history", "drawn_text"); err != nil {
		return err
	} else if !present {
		if _, err := tx.Exec("ALTER TABLE prompt_history ADD COLUMN drawn_text TEXT"); err != nil {
			return err
		}
	}
	// pragma_table_info leaves generated columns out.
	var generated bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_xinfo('prompt_history') WHERE name = 'search_text')`).Scan(&generated); err != nil {
		return err
	}
	if !generated {
		if _, err := tx.Exec(`ALTER TABLE prompt_history ADD COLUMN search_text TEXT
    GENERATED ALWAYS AS (COALESCE(drawn_text, text)) VIRTUAL`); err != nil {
			return err
		}
	}
	if err := backfillPromptDrawnText(tx, promptDrawnBackfillBatch); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS prompt_history_text_insert;
DROP TRIGGER IF EXISTS prompt_history_text_delete;
DROP TRIGGER IF EXISTS prompt_history_text_update;
DROP TABLE IF EXISTS prompt_history_text;
CREATE VIRTUAL TABLE prompt_history_text USING fts5(
    search_text, content='prompt_history', content_rowid='history_id',
    tokenize='trigram');
CREATE TRIGGER prompt_history_text_insert AFTER INSERT ON prompt_history BEGIN
    INSERT INTO prompt_history_text(rowid, search_text)
        VALUES (new.history_id, new.search_text);
END;
CREATE TRIGGER prompt_history_text_delete AFTER DELETE ON prompt_history BEGIN
    INSERT INTO prompt_history_text(prompt_history_text, rowid, search_text)
        VALUES ('delete', old.history_id, old.search_text);
END;
CREATE TRIGGER prompt_history_text_update AFTER UPDATE OF text, drawn_text ON prompt_history BEGIN
    INSERT INTO prompt_history_text(prompt_history_text, rowid, search_text)
        VALUES ('delete', old.history_id, old.search_text);
    INSERT INTO prompt_history_text(rowid, search_text)
        VALUES (new.history_id, new.search_text);
END;
INSERT INTO prompt_history_text(prompt_history_text) VALUES ('rebuild');
INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
PRAGMA user_version=%[1]d;`, promptHistoryDrawnRevision)); err != nil {
		return err
	}
	return tx.Commit()
}

// promptDrawnBackfillBatch is how many prompts backfillPromptDrawnText reads
// at a time, so the migration holds one batch of prompt text, not the whole
// history.
const promptDrawnBackfillBatch = 1000

// backfillPromptDrawnText sets `drawn_text` on every stored prompt whose
// drawn form differs, reading batch prompts at a time in history order. Each
// batch's rows are closed before its updates run.
func backfillPromptDrawnText(tx *Transaction, batch int) error {
	type drawnPrompt struct {
		id    int64
		drawn string
	}
	var last int64
	for first := true; ; first = false {
		var rows *sql.Rows
		var err error
		if first {
			rows, err = tx.Query(`SELECT history_id, text FROM prompt_history
    WHERE drawn_text IS NULL ORDER BY history_id LIMIT ?1`, batch)
		} else {
			rows, err = tx.Query(`SELECT history_id, text FROM prompt_history
    WHERE history_id > ?1 AND drawn_text IS NULL ORDER BY history_id LIMIT ?2`, last, batch)
		}
		if err != nil {
			return err
		}
		scanned := 0
		var changed []drawnPrompt
		for rows.Next() {
			var text string
			if err := rows.Scan(&last, &text); err != nil {
				rows.Close()
				return err
			}
			scanned++
			if drawn := promptDrawnText(text); drawn.Valid {
				changed = append(changed, drawnPrompt{last, drawn.String})
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, prompt := range changed {
			if _, err := tx.Exec("UPDATE prompt_history SET drawn_text = ?2 WHERE history_id = ?1", prompt.id, prompt.drawn); err != nil {
				return err
			}
		}
		if scanned < batch {
			return nil
		}
	}
}
