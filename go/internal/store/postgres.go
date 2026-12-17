// The daemon store on PostgreSQL: how a process reaches its database, and
// which part of that database is its own.
//
// One PostgreSQL schema (a namespace inside a database) holds one Mjolnir
// instance's store. Every connection starts with search_path set to it, so
// the store's SQL never names it.

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/BrokkAi/mjolnir/go/internal/pglocal"
)

// minimumPostgresVersion is the oldest server the store's SQL runs on, as
// server_version_num reports it: schema v1 uses IS JSON, which PostgreSQL 16
// added.
const minimumPostgresVersion = 160000

// maxPostgresIdentifier is the longest name PostgreSQL keeps whole
// (NAMEDATALEN - 1); it cuts a longer one, so two could become the same.
const maxPostgresIdentifier = 63

// PostgresConfig names one store: a database and the schema within it.
type PostgresConfig struct {
	// URL is a PostgreSQL connection URL or keyword/value string. It holds a
	// password, so it is never logged or put in an error.
	URL string
	// Schema is the PostgreSQL schema holding the store (PostgresSchemaFor).
	Schema string
}

// String names the store without its credentials.
func (c PostgresConfig) String() string { //l10n:ignore debug form for logs and test failures
	return fmt.Sprintf("PostgresConfig { schema: %q, .. }", c.Schema)
}

// GoString keeps the URL out of %#v.
func (c PostgresConfig) GoString() string { return c.String() }

// PostgresSchemaFor is the schema of the named instance, "mj" for the
// default one. Different instances never share a schema: a name PostgreSQL
// would change (its case, a character it does not take, its length) carries
// a digest of the original.
func PostgresSchemaFor(instance string) string {
	if instance == "" {
		return "mj"
	}
	var name strings.Builder
	name.WriteString("mj_")
	for _, r := range instance {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			name.WriteRune(r)
		} else {
			name.WriteByte('_')
		}
	}
	if name.String() == "mj_"+instance && name.Len() <= maxPostgresIdentifier {
		return name.String()
	}
	digest := sha256.Sum256([]byte(instance))
	suffix := "_" + hex.EncodeToString(digest[:8])
	return name.String()[:min(name.Len(), maxPostgresIdentifier-len(suffix))] + suffix
}

// Database is an open store. It is safe for concurrent use.
type Database struct {
	// pool serves the store's own upkeep: migrations and locks.
	pool *sql.DB
	// writers hold connections that collect what they change (newWriter).
	writers *sql.DB
	// readers hold connections the server lets nothing be written on.
	readers *sql.DB
	schema  string
	server  int
	version string
	// config is what every connection starts from.
	config *pgx.ConnConfig
	// private is Mjolnir's own server, nil when someone else runs the server.
	private *pglocal.Server
	// leader is this process's hold on the store while it runs it.
	leader *leadership
	// location is the data directory's database path the store belongs to,
	// empty for a store opened by its configuration alone.
	location string
	// writeLock is the advisory lock a writing transaction holds.
	writeLock int64
	// away is a server that did not come back in time, until it answers.
	away atomic.Bool
	// single is a store opened for one connection, which closes it.
	single bool
}

// UnsupportedPostgresVersion is a server too old for the store.
type UnsupportedPostgresVersion struct {
	// Found is the server's own version text.
	Found string
}

func (e UnsupportedPostgresVersion) Error() string {
	return fmt.Sprintf("PostgreSQL %s is too old for Mjolnir; it needs version %d or newer",
		e.Found, minimumPostgresVersion/10000)
}

// OpenDatabase connects to the store config names and checks that the server
// can hold it. It neither creates nor migrates the schema; Migrate does.
func OpenDatabase(ctx context.Context, config PostgresConfig) (*Database, error) {
	if config.URL == "" {
		return nil, errors.New("no PostgreSQL connection is configured")
	}
	if config.Schema == "" || len(config.Schema) > maxPostgresIdentifier || strings.ContainsRune(config.Schema, 0) {
		return nil, fmt.Errorf("%q cannot name a PostgreSQL schema", config.Schema)
	}
	connection, err := pgx.ParseConfig(config.URL)
	if err != nil {
		// The parser's error quotes the string it was given, and removes
		// only the passwords it recognizes in it.
		return nil, errors.New("the configured PostgreSQL connection string is not valid")
	}
	// pg_temp comes last so that a temporary table can never stand in for one
	// of the store's.
	connection.RuntimeParams["search_path"] = pgx.Identifier{config.Schema}.Sanitize() + ", pg_temp"
	connection.RuntimeParams["application_name"] = "mjolnir"
	connection.RuntimeParams["timezone"] = "UTC"

	prepare := func(_ context.Context, connection *pgx.Conn) error {
		registerStoreTypes(connection.TypeMap())
		return nil
	}
	reading := connection.Copy()
	reading.RuntimeParams["default_transaction_read_only"] = "on"
	database := &Database{
		pool:    openPool(connection, prepare),
		readers: openPool(reading, prepare),
		writers: openPool(connection, func(ctx context.Context, connection *pgx.Conn) error {
			if err := prepare(ctx, connection); err != nil {
				return err
			}
			_, err := connection.Exec(ctx, captureChanges, pgx.QueryExecModeSimpleProtocol)
			return err
		}),
		schema: config.Schema,
		config: connection,
	}
	digest := sha256.Sum256([]byte("mjolnir write " + config.Schema))
	database.writeLock = int64(binary.BigEndian.Uint64(digest[:8]))
	// A connection costs the server a process and this one a handshake, so
	// the ones readers use are kept for the next reader.
	database.readers.SetMaxIdleConns(idleReadersPerStore)
	if err := database.greet(ctx); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("connect to PostgreSQL at %s: %w", postgresAddress(connection), err)
	}
	if database.server < minimumPostgresVersion {
		_ = database.Close()
		return nil, UnsupportedPostgresVersion{Found: database.version}
	}
	return database, nil
}

func openPool(config *pgx.ConnConfig, prepare func(context.Context, *pgx.Conn) error) *sql.DB {
	return sql.OpenDB(waitingConnector{stdlib.GetConnector(*config, stdlib.OptionAfterConnect(prepare))})
}

// waitingConnector asks a server again that has no connection to spare. The
// limit is the server's, other programs use it up too, and what the daemon
// does with a connection takes moments.
type waitingConnector struct{ driver.Connector }

// longestConnectionWait ends the wait. Everyone who has a connection may be
// waiting here for a second one, and only a failure gets them out of that.
const longestConnectionWait = 30 * time.Second

func (c waitingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	started := time.Now()
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		connection, err := c.Connector.Connect(ctx)
		// too_many_connections
		if !postgresErrorIs(err, "53300") || time.Since(started) > longestConnectionWait {
			if waited := time.Since(started); err == nil && waited > time.Second {
				slog.Warn("waited for a connection because the PostgreSQL server had none left", "elapsed", waited)
			}
			return connection, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

// greet asks the server for its version. A server that says it is still
// starting is asked again until it has: it is replaying its log, and only it
// knows for how long.
func (d *Database) greet(ctx context.Context) error {
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		err := d.pool.QueryRowContext(ctx,
			"SELECT current_setting('server_version_num')::int, current_setting('server_version')",
		).Scan(&d.server, &d.version)
		if !postgresErrorIs(err, "57P03") { // cannot_connect_now
			return err
		}
		slog.Debug("the PostgreSQL server is starting", "error", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// postgresAddress is where connection goes: what a person needs to find the
// server, and nothing secret.
func postgresAddress(connection *pgx.ConnConfig) string {
	if strings.HasPrefix(connection.Host, "/") {
		return connection.Host
	}
	return fmt.Sprintf("%s:%d", connection.Host, connection.Port)
}

// Schema is the PostgreSQL schema holding the store.
func (d *Database) Schema() string { return d.schema }

// Close releases every connection.
func (d *Database) Close() error { return d.close(true) }

// close is Close, and waits for a private server to stop only with wait.
func (d *Database) close(wait bool) error {
	err := errors.Join(d.pool.Close(), d.writers.Close(), d.readers.Close())
	switch {
	case d.private == nil:
	case wait:
		err = errors.Join(err, d.private.Close())
	default:
		err = errors.Join(err, d.private.Leave())
	}
	return err
}

// idleReadersPerStore is the readers' connections kept open between reads.
const idleReadersPerStore = 8

// captureChanges prepares a writer's connection: the triggers of the tables
// that publish records put what changed into mj_changed (mj_capture_change in
// the schema), and the server refuses a commit that did not look at it.
const captureChanges = `
CREATE TEMPORARY TABLE mj_changed (kind TEXT, key TEXT, PRIMARY KEY (kind, key)) ON COMMIT DELETE ROWS;
CREATE CONSTRAINT TRIGGER mj_refuse_unchecked AFTER INSERT ON pg_temp.mj_changed
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION mj_refuse_unchecked();
SET mj.capture = on`

// newWriter is a connection that may write. Close gives it back.
func (d *Database) newWriter() (*Connection, error) {
	pinned, err := d.writers.Conn(context.Background())
	if err != nil {
		return nil, fmt.Errorf("connect to PostgreSQL to write the store: %w", err)
	}
	return &Connection{pinned: pinned, database: d}, nil
}

// newReader is a connection that only reads.
func (d *Database) newReader() *reader {
	return &reader{Connection: &Connection{database: d}}
}

// postgresErrorIs reports whether the server refused a statement with one of
// the given SQLSTATE codes.
func postgresErrorIs(err error, codes ...string) bool {
	var failure *pgconn.PgError
	if !errors.As(err, &failure) {
		return false
	}
	for _, code := range codes {
		if failure.Code == code {
			return true
		}
	}
	return false
}
