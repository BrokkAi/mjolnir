# Migrating the daemon's PostgreSQL store

The daemon keeps its state in PostgreSQL 16 or newer: in a server Mjolnir runs
itself (`go/internal/pglocal`) or in one the owner names under `[database]`.
This note says how its schema changes, and what makes a change slow.

## Adding a revision

1. Write `go/internal/store/data/postgres/NNNN_<name>.sql`. The runner executes
   the file in one transaction, with `search_path` set to the store's schema, so
   it names no schema. `{{trgm}}` is the schema of the `pg_trgm` extension.
2. Add its entry to `postgresMigrations` in `go/internal/store/postgres_migrate.go`
   with the next revision, and say whether it is breaking and why. A breaking
   revision raises the store's `minimum_compatible_revision`; a build that knows
   only earlier revisions then refuses the store.
3. Never edit a revision that a release has shipped.

`Database.Migrate` runs under an advisory lock named for the schema, so two
starting processes do not migrate twice. `mj_schema_migrations` records each
revision. Revision numbers start at 1 and have nothing to do with the SQLite
store's, which ended at `schemaVersion`.

Conventions, which the head of `0001_schema.sql` repeats: `TEXT` columns are
`COLLATE "C"`; JSON documents are `TEXT`, read with `mj_json` and never with a
bare cast, because transcripts hold `\u0000` and unpaired surrogates; flags are
`BIGINT` 0 or 1; `row_seq` keeps insertion order where a query lists rows in it.

## What is slow on a large store

`materialized_transcript_items`, `api_events` and `native_agent_transcript` hold
almost all bytes, up to many GB. Startup must not read or write all of them.

Cheap, because only the catalog changes:

- `ADD COLUMN` that is nullable or has a constant default;
- `DROP COLUMN`, `RENAME`, dropping a constraint or an index;
- `ADD CONSTRAINT ... NOT VALID`.

Expensive, because the whole table is read or rewritten:

- `UPDATE` without a narrow `WHERE`: every row gets a new version, and the old
  ones stay until vacuum;
- `ALTER COLUMN ... TYPE`, a volatile default, or a `STORED` generated column:
  each rewrites the table and every index on it;
- `CREATE INDEX`, `SET NOT NULL` and `VALIDATE CONSTRAINT`: each scans the table,
  and an index over an expression on a JSON document parses every document.
  `CREATE INDEX CONCURRENTLY` cannot run in the runner's transaction.

PostgreSQL stores long values out of line (TOAST), so an `UPDATE` that leaves
`body_json` alone does not copy it, and the order of columns does not matter for
speed. That differs from the SQLite store, where both did.

So, for a large table:

- Put indexed metadata in a narrow sidecar table keyed like the large one, or in
  a new nullable column.
- Fill it after the daemon serves, in small transactions that a handoff can
  cancel, as `backfillToolDetails` (`go/internal/daemon/daemon_process.go`) does
  with `store.BackfillToolDetailsBatch`. Readers handle rows that are not filled
  yet.
- Do not encode evolving sets (harnesses, target kinds, session states) in
  `CHECK(col IN (...))`. Validate them in Go.

## Tests

`TestPostgresSchemaHoldsEverythingTheSQLiteStoreHolds` compares revision 1 with
the last SQLite schema. Test a breaking revision against a store written by the
previous one (`StoreIdentity.revision` stops `Migrate` early in a test), and run
the upgrade tests in `go/cmd/mj`.

## The SQLite ladder

`database_schema.go` and `data/database/baseline*.sql` exist to bring the
`mj.sqlite3` of any earlier release to the last SQLite revision, in place, before
`import_sqlite.go` converts it and fences the file. The ladder is closed: nothing is added to it.
The measurements behind its own rules are in this file's history.
