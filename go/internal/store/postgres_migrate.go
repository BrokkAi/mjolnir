// The PostgreSQL store's schema revisions.
//
// A revision is never edited once a release has shipped it. The next change
// is a new file and a new entry in postgresMigrations. These revisions have
// nothing to do with the SQLite store's, which ended at schemaVersion.

package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

//go:embed data/postgres/0001_schema.sql
var postgresSchemaV1 string

type postgresMigration struct {
	revision int64
	name     string
	// breaking is whether a build that knows only the previous revision can no
	// longer read and write the store safely. State the reason beside it.
	breaking bool
	script   string
}

// postgresMigrations are the revisions in order, starting at 1 without gaps.
var postgresMigrations = []postgresMigration{
	// Breaking: there is no earlier revision.
	{revision: 1, name: "schema", breaking: true, script: postgresSchemaV1},
}

// postgresRevision is the revision this build reads and writes.
var postgresRevision = postgresMigrations[len(postgresMigrations)-1].revision

// StoreSchemaVersion is postgresRevision for callers that compare stores of
// two hosts.
func StoreSchemaVersion() int64 { return postgresRevision }

// ForeignPostgresSchema is a schema that holds something other than a
// Mjolnir store. Nothing in it was changed.
type ForeignPostgresSchema struct {
	Schema string
	// Object is one of the things found there.
	Object string
}

func (e ForeignPostgresSchema) Error() string { return e.Words().English() }

// Words is the refusal for a person, in any language.
func (e ForeignPostgresSchema) Words() l10n.Message {
	return l10n.Msg("The PostgreSQL schema %s already holds %s, which is not part of a Mjolnir store. "+
		"Choose an empty schema or database.", e.Schema, e.Object)
}

// AdministratorNeeded is something the store needs on its server and the role
// it connects as may not do. Statements do it, for someone who may.
type AdministratorNeeded struct{ Role, Database, Statements string }

func (e AdministratorNeeded) Error() string { return e.Words().English() }

// Words is the refusal for a person, in any language.
func (e AdministratorNeeded) Words() l10n.Message {
	return l10n.Msg("The PostgreSQL role %s may not prepare the database %s for Mjolnir's sessions. "+
		"Have an administrator run this in that database: %s", e.Role, e.Database, e.Statements)
}

// StoreIdentity is what a new store records about itself. An existing store
// keeps what it has.
type StoreIdentity struct {
	// Owner is the ownership identity workers are stamped with.
	Owner core.InstanceIdentity
	// StoreID names this store and no other; empty for a store that begins
	// here, which gets a new one.
	StoreID string
	// Instance is the --instance name, empty for the default one.
	Instance string
	// Importing makes a new store that nobody can use before another store's
	// records are in it.
	Importing bool
	// revision is where to stop, for records that another store had at an
	// earlier revision; 0 is this build's.
	revision int64
}

// UnfinishedImport is a store whose records have not all arrived.
type UnfinishedImport struct{}

func (UnfinishedImport) Error() string {
	return "the PostgreSQL store is still waiting for the records of the store it replaces; start the Mjolnir daemon to finish the conversion"
}

// Migrate brings the store to this build's revision, creating it when the
// schema is empty. Any number of processes may call it at once: one does the
// work and the others find it done. Each revision commits whole or not at
// all. A store newer than this build is left alone, and refused unless it
// says this build may still use it.
func (d *Database) Migrate(ctx context.Context, identity StoreIdentity) (err error) {
	if err := core.ValidateID("instance identity", string(identity.Owner)); err != nil {
		return err
	}
	connection, err := d.pool.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL to migrate the store: %w", err)
	}
	defer connection.Close()
	// The lock belongs to the connection, so the server releases it when this
	// process dies. Its key names the schema: stores in one database do not
	// wait for each other.
	if _, err := connection.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended('mjolnir migrate ' || $1::text, 0))", d.schema); err != nil {
		return fmt.Errorf("wait for another process to finish migrating the store: %w", err)
	}
	defer func() {
		// The pool keeps the connection, so the lock must go even when ctx is
		// cancelled.
		_, unlockErr := connection.ExecContext(context.WithoutCancel(ctx),
			"SELECT pg_advisory_unlock(hashtextextended('mjolnir migrate ' || $1::text, 0))", d.schema)
		if unlockErr != nil && err == nil {
			err = fmt.Errorf("release the store's migration lock: %w", unlockErr)
		}
	}()

	state, found, err := d.readRevision(ctx, connection)
	if err != nil {
		return err
	}
	if !found {
		if err := d.prepareEmptySchema(ctx, connection); err != nil {
			return err
		}
	}
	for _, migration := range postgresMigrations {
		if migration.revision <= state.revision {
			continue
		}
		if identity.revision != 0 && migration.revision > identity.revision {
			break
		}
		started := time.Now()
		if err := d.apply(ctx, connection, migration, identity); err != nil {
			return fmt.Errorf("migrate the store to revision %d (%s): %w", migration.revision, migration.name, err)
		}
		slog.Info("store migrated", "revision", migration.revision, "elapsed", time.Since(started))
	}
	if identity.Importing {
		return nil
	}
	return d.checkRevision(ctx, connection)
}

// CheckSchema verifies, changing nothing, that this build can use the store.
func (d *Database) CheckSchema(ctx context.Context) error {
	return d.checkRevision(ctx, d.pool)
}

// schemaState is which builds may use a store.
type schemaState struct {
	revision          int64
	minimumCompatible *int64
	importing         bool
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

// postgresRow is what reading the revision needs of a pool or a connection.
type postgresRow interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (d *Database) checkRevision(ctx context.Context, from postgresRow) error {
	state, found, err := d.readRevision(ctx, from)
	if err != nil {
		return err
	}
	if !found {
		return core.StoreSchemaMismatch{Supported: postgresRevision, Reason: core.StoreSchemaMismatchReasonNeedsMigration{}}
	}
	if state.importing {
		return UnfinishedImport{}
	}
	return state.ensureSupportedBy(postgresRevision)
}

// schemaState is the revision of the store the connection is to.
func (c *Connection) schemaState() (schemaState, error) {
	state, found, err := c.database.readRevision(context.Background(), c.current())
	if err == nil && !found {
		err = core.StoreSchemaMismatch{Supported: postgresRevision, Reason: core.StoreSchemaMismatchReasonNeedsMigration{}}
	}
	return state, err
}

// readRevision is the store's revision and compatibility floor, or false when
// the schema holds no store.
func (d *Database) readRevision(ctx context.Context, from postgresRow) (schemaState, bool, error) {
	var state schemaState
	err := from.QueryRowContext(ctx,
		"SELECT revision, minimum_compatible_revision, importing FROM mj_metadata").Scan(&state.revision, &state.minimumCompatible, &state.importing)
	switch {
	case postgresErrorIs(err, "42P01"):
		// Undefined table: no store here yet.
		return schemaState{}, false, nil
	case errors.Is(err, sql.ErrNoRows):
		return schemaState{}, false, core.StoreSchemaMismatch{Supported: postgresRevision, Reason: core.StoreSchemaMismatchReasonInvalidCompatibilityMetadata{}}
	case err != nil:
		return schemaState{}, false, fmt.Errorf("read the store's revision: %w", err)
	}
	return state, true, nil
}

// schemaNeeds is what has to be made before the store's first migration.
type schemaNeeds struct{ schema, trigrams bool }

// whatSchemaNeeds looks at a database without a store, and refuses it when
// the store cannot be made there. It changes nothing.
func (d *Database) whatSchemaNeeds(ctx context.Context, from postgresRow) (schemaNeeds, error) {
	var role, name string
	var exists, mayCreateSchema, maySchema, trigrams, trigramsOffered, mayTrigrams bool
	if err := from.QueryRowContext(ctx, `
		SELECT current_user, current_database(), n.oid IS NOT NULL,
			has_database_privilege(current_database(), 'CREATE'),
			coalesce(has_schema_privilege(n.oid, 'CREATE') AND has_schema_privilege(n.oid, 'USAGE'), false),
			EXISTS (SELECT 1 FROM pg_catalog.pg_extension WHERE extname = 'pg_trgm'),
			EXISTS (SELECT 1 FROM pg_catalog.pg_available_extensions WHERE name = 'pg_trgm'),
			(SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user)
				OR has_database_privilege(current_database(), 'CREATE') AND EXISTS (
					SELECT 1 FROM pg_catalog.pg_available_extension_versions WHERE name = 'pg_trgm' AND trusted)
		FROM (SELECT 1) AS one LEFT JOIN pg_catalog.pg_namespace n ON n.nspname = $1`, d.schema).Scan(
		&role, &name, &exists, &mayCreateSchema, &maySchema, &trigrams, &trigramsOffered, &mayTrigrams); err != nil {
		return schemaNeeds{}, fmt.Errorf("look for the PostgreSQL schema %q: %w", d.schema, err)
	}
	var object string
	err := from.QueryRowContext(ctx, `
		SELECT name FROM (
			SELECT c.relname::text AS name, c.relnamespace AS namespace FROM pg_catalog.pg_class c
			UNION ALL SELECT p.proname::text, p.pronamespace FROM pg_catalog.pg_proc p
			UNION ALL SELECT t.typname::text, t.typnamespace FROM pg_catalog.pg_type t
		) AS objects JOIN pg_catalog.pg_namespace n ON n.oid = objects.namespace
		WHERE n.nspname = $1 ORDER BY name LIMIT 1`, d.schema).Scan(&object)
	switch {
	case err == nil:
		return schemaNeeds{}, ForeignPostgresSchema{Schema: d.schema, Object: object}
	case !errors.Is(err, sql.ErrNoRows):
		return schemaNeeds{}, fmt.Errorf("check that the PostgreSQL schema %q is empty: %w", d.schema, err)
	case !trigrams && !trigramsOffered:
		return schemaNeeds{}, l10n.Errorf("The PostgreSQL server does not offer the extension pg_trgm, which Mjolnir's sessions need. " +
			"Install the server's contrib package.")
	}
	// Someone who may do it does all of it at once. An administrator may also
	// have made the schema beforehand, for a role that cannot.
	var statements []string
	schema, owner := pgx.Identifier{d.schema}.Sanitize(), pgx.Identifier{role}.Sanitize()
	if !exists && !mayCreateSchema {
		statements = append(statements, "CREATE SCHEMA "+schema+" AUTHORIZATION "+owner+";")
	} else if exists && !maySchema {
		statements = append(statements, "GRANT ALL ON SCHEMA "+schema+" TO "+owner+";")
	}
	if !trigrams && !mayTrigrams {
		statements = append(statements, "CREATE EXTENSION pg_trgm SCHEMA public;")
	}
	if len(statements) > 0 {
		return schemaNeeds{}, AdministratorNeeded{Role: role, Database: name, Statements: strings.Join(statements, " ")}
	}
	return schemaNeeds{schema: !exists, trigrams: !trigrams}, nil
}

// prepareEmptySchema makes the schema and the extension the store needs,
// unless they are there.
func (d *Database) prepareEmptySchema(ctx context.Context, connection *sql.Conn) error {
	needs, err := d.whatSchemaNeeds(ctx, connection)
	if err != nil {
		return err
	}
	if needs.schema {
		if _, err := connection.ExecContext(ctx, "CREATE SCHEMA "+pgx.Identifier{d.schema}.Sanitize()); err != nil {
			return fmt.Errorf("create the PostgreSQL schema %q: %w", d.schema, err)
		}
	}
	if needs.trigrams {
		// The extension goes where the database's own extensions go, not into
		// the store's schema: another store in this database shares it, and
		// may just have added it (duplicate object or key).
		if _, err := connection.ExecContext(ctx, "CREATE EXTENSION pg_trgm SCHEMA public"); err != nil && !postgresErrorIs(err, "42710", "23505") {
			return fmt.Errorf("install the PostgreSQL extension pg_trgm: %w", err)
		}
	}
	return nil
}

// trigramSchema is the schema pg_trgm is installed in, or sql.ErrNoRows.
func (d *Database) trigramSchema(ctx context.Context, connection *sql.Conn) (string, error) {
	var schema string
	err := connection.QueryRowContext(ctx, `SELECT n.nspname FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'pg_trgm'`).Scan(&schema)
	return schema, err
}

// apply runs one migration and records it, in one transaction.
func (d *Database) apply(ctx context.Context, connection *sql.Conn, migration postgresMigration, identity StoreIdentity) error {
	script := migration.script
	if strings.Contains(script, "{{trgm}}") {
		schema, err := d.trigramSchema(ctx, connection)
		if err != nil {
			return fmt.Errorf("find the PostgreSQL extension pg_trgm: %w", err)
		}
		script = strings.ReplaceAll(script, "{{trgm}}", pgx.Identifier{schema}.Sanitize())
	}
	transaction, err := connection.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	// The simple protocol takes a script of several statements.
	if _, err := transaction.ExecContext(ctx, script, pgx.QueryExecModeSimpleProtocol); err != nil {
		return err
	}
	if migration.revision == 1 {
		if _, err := transaction.ExecContext(ctx, `INSERT INTO mj_metadata
			(singleton, store_id, owner, instance_name, revision, minimum_compatible_revision, importing)
			VALUES (1, coalesce(nullif($1, ''), gen_random_uuid()::text), $2, $3, 1, 1, $4)`,
			identity.StoreID, string(identity.Owner), identity.Instance, identity.Importing); err != nil {
			return err
		}
	} else if _, err := transaction.ExecContext(ctx, `UPDATE mj_metadata SET revision = $1, updated_at = now(),
		minimum_compatible_revision = CASE WHEN $2 THEN $1 ELSE minimum_compatible_revision END`,
		migration.revision, migration.breaking); err != nil {
		return err
	}
	if _, err := transaction.ExecContext(ctx, "INSERT INTO mj_schema_migrations(revision, name) VALUES ($1, $2)",
		migration.revision, migration.name); err != nil {
		return err
	}
	return transaction.Commit()
}
