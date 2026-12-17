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
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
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
	pool   *sql.DB
	schema string
	server int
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

	database := &Database{pool: stdlib.OpenDB(*connection), schema: config.Schema}
	var version string
	if err := database.pool.QueryRowContext(ctx,
		"SELECT current_setting('server_version_num')::int, current_setting('server_version')",
	).Scan(&database.server, &version); err != nil {
		database.pool.Close()
		return nil, fmt.Errorf("connect to PostgreSQL at %s: %w", postgresAddress(connection), err)
	}
	if database.server < minimumPostgresVersion {
		database.pool.Close()
		return nil, UnsupportedPostgresVersion{Found: version}
	}
	return database, nil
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
func (d *Database) Close() error { return d.pool.Close() }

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
