# Migrate the Mjolnir daemon store to PostgreSQL-only

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This document must be maintained in accordance with `.agents/PLANS.md` at the repository root.

## Purpose / Big Picture

Make PostgreSQL the only database used by the Mjolnir daemon. An operator can provide an existing PostgreSQL connection, or a non-technical local user can let Mjolnir provision and supervise a private, local-only PostgreSQL cluster. Existing installations with `mj.sqlite3` convert their controller state through a one-time, offline importer; once converted, the old SQLite daemon store is no longer opened or supported. Mjolnir owns the PostgreSQL server binaries, private network/socket configuration, backups, and version upgrades in managed-local mode; in external mode the database operator owns server upgrades and Mjolnir owns schema migrations and compatibility checks.

The result must remain observable through the normal product surfaces: `mj` starts a daemon that serves the existing HTTP API and TUI, sessions run and persist across daemon restarts, upgrades apply schema migrations without manual data resets, and `mj doctor` and `mj daemon status` report database health. The schema, change feed, event sequencing, and ownership tables must also be safe for multiple daemon processes to share one PostgreSQL database in a later phase, even though the first implementation still runs one active daemon leader per store.

Scope boundaries:

- PostgreSQL replaces the daemon/controller store previously stored in `mj.sqlite3`. The worker-side on-target journal `relay.db`, native harness SQLite databases, and offline harness import readers remain SQLite; they are data-plane/harness formats, not the daemon backend.
- Checkpoints, attachments, tool-detail files, mirrors, project memory, config, profile homes, worker roots, and logs stay in the data/config directories during this plan. Database fields that refer to them must use opaque locators rather than new filesystem-path coupling, so shared artifact storage can be added later.
- Multi-user identity, sharing, orgs/teams, presence, active-active daemon request routing, session ownership leases in action, worker network transport, and shared artifact/object storage are follow-up work. This plan builds the database primitives those features need.

## Progress

All of this is on the remote branch `ci/postgresql-store`, not on master (see the Decision Log).

- [x] (2026-12-17) Milestone 1: the test harness (`go/internal/store/storetest`, `go/scripts/with-test-postgres.sh COMMAND`), PostgreSQL in the Linux and Windows CI lanes, `pgx`, `store.PostgresConfig`, `store.OpenDatabase`.
- [x] (2026-12-17) Milestone 2: schema v1 (`go/internal/store/data/postgres/0001_schema.sql`), the migration runner under an advisory lock, compatibility metadata and the store identity in `mj_metadata` (`postgres_migrate.go`). `TestPostgresSchemaHoldsEverythingTheSQLiteStoreHolds` compares it with the SQLite ladder and fails when upstream adds something to SQLite alone.
- [x] (2026-12-17) Milestone 3: the pooled connection layer, all store SQL, full-text and prompt search, transaction change capture with the durable outbox, and sequences in commit order.
- [x] (2026-12-17) Milestone 4: `[database]`, `MJ_DATABASE_URL`, `MJ_DATABASE_URL_FILE` and `MJ_DATABASE_SCHEMA`; one leading daemon with an epoch (`leadership.go`); the directory's `store.json` (`store_record.go`); startup, handoff and fencing.
- [x] (2026-12-17) Milestone 4, health: `mj daemon status`, `mj doctor` (`store.database`) and `mj database status` name the database, its size and its open connections; the daemon drops entries of `mj_change_outbox` after an hour; a connection waits up to 30 s while the server has none left (SQLSTATE 53300), instead of the daemon guessing a pool size.
- [x] (2026-12-17) Milestone 4, docs: the configuration reference says that the API token, cookie key and VAPID key stay files in the data directory.
- [x] (2026-12-17) Milestone 5: the importer (`import_sqlite.go`, `go/internal/store/sqliteimport`), run by the daemon's first start, with progress, verification and a fence in the old file.
- [x] (2026-12-17) Milestone 5, evidence: 1,593 SQLite stores that the old build's own tests left behind were converted. 1,515 arrived with every row equal (12,606 rows in 63 tables) and one was skipped; none differed. The other 77 were refused, by design (damaged or newer stores) or for tables that only a test invents. A store of 4.8 GB (1.2 million transcript rows, 1 million events) converts in 2 min 43 s with about 110 MB of memory and takes 3.3 GB afterwards.
- [x] (2026-12-17) Two independent reviews, of the conversion with its fences and of the private server with the moves, found twenty defects. All are fixed; the Surprises and the Decision Log below say what they taught.
- [x] (2026-12-17) Milestone 6: the private server (`go/internal/pglocal`), its pinned programs (`go/internal/harnessinstall/postgres_runtime.go`), its upgrade to another major version, `mj database status` and `mj database move`.
- [x] (2026-12-17) Milestone 6, an existing server: `mj database move URL` names one, also before the first start; a role that may not create what the store needs gets the exact SQL for an administrator (`AdministratorNeeded`), and `mj doctor` and `mj database status` make the same check.
- [x] (2026-12-17) `mj migrate` takes the store along as one copy (`store_migrate.go`), into a private server on the destination.
- [x] (2026-12-17) Milestone 7, docs: the English docs, the `mj` skill, `.agents/docs/schema-migrations.md` and `AGENTS.md` (migrations, tests, how to pin a PostgreSQL release). The Spanish, French and Portuguese pages show as stale, as `.agents/docs/docs-translation.md` has it.
- [x] (2026-12-17) Milestone 7, use: `mj database psql` opens the store, read-only unless asked otherwise; a client's `MJ_DATABASE_URL` reaches the daemon it launches, and the daemon hides it from what it starts; a first start without access to github.com uses the computer's own PostgreSQL 16 or newer.
- [x] (2026-12-17) Milestone 7, CI and scripts: a PostgreSQL server in the macOS lane; every script under `tests/e2e` and the analysis scripts read the store through `tests/e2e/store_db.py`.
- [ ] Milestone 8: merge master (and carry every SQLite revision above 213 into the importer's ladder and the PostgreSQL schema), final validation, and landing on master.

## Surprises & Discoveries

- The store is not a thin data layer over a database file. `go/internal/store` has roughly 53,000 non-test lines across 74 files, hundreds of package-level functions, about 1,300 query/exec call sites, and `DatabasePath()` defaults repeatedly. There is no repository interface or SQL builder; all SQL is inline.
- SQLite features are pervasive in query logic: JSON1 (`json_extract`, `json_type`, `json_valid`, `json_each`, and related functions), FTS5 (`prompt_history_text` with trigram tokenization and `history_messages_fts` with porter tokenization), `rowid` ordering, `AUTOINCREMENT`/`sqlite_sequence`, `INSERT OR IGNORE/REPLACE`, `GLOB`, `typeof`, `strftime`/`julianday`, PRAGMAs, and `STRICT`/`WITHOUT ROWID` tables.
- The committed-state cache is built on SQLite-specific mechanics in `go/internal/store/database_committed.go`: connection-local temporary triggers on observed tables call a Go-registered scalar function `mj_changed_record`; `beginOperation`/`commitChecked` re-read changed records before commit; SQLite driver commit and rollback hooks enforce checking. This mechanism must be redesigned, not translated line for line.
- The single-writer FIFO lane in `go/internal/store/database_writer.go` is process-global. It makes current correctness easy to preserve for one daemon, but several mutations are read-modify-write JSON updates or check-then-insert paths that rely on serialization. The PostgreSQL schema and mutation layer must use transactions, row locks/advisory transaction locks, unique constraints/generation CAS, or serializable retries so correctness does not depend on one process.
- `api_events.seq` and `alert_events.sequence` depend on SQLite `AUTOINCREMENT`/`sqlite_sequence` so cursors never move backward and visibility follows commit order. A bare PostgreSQL identity/sequence allocates before commit and can commit out of order; event allocation needs transaction-serialized commit ordering.
- Daemon exclusivity today is a local `flock` (`ControllerStoreGuard` in `go/internal/controller/controller.go`) plus a data-directory fence and local `daemon.json`/API endpoint metadata. Startup migration runs under that local lock. Instance-wide values including API token, cookie key/revocations, VAPID key, and `instance-identity` live in the local data directory.
- The daemon’s in-memory owner state, committed cache, session actors, wait handles, SSE feeds, and singleton background loops all assume one process owns the store. For the first PostgreSQL release, a PostgreSQL-backed single active leader preserves those semantics; the schema and change feed must still be designed for multiple daemons.
- Local non-database state remains after the database move: checkpoints, attachments, `.mjtd` tool details, mirrors, project memory, workers/`relay.db`, config/profiles/credentials, logs, uploads, and keys. A deployment still needs a persistent volume for those unless or until artifact storage and secrets move.
- Existing tests are heavily coupled to SQLite files and internals: about 67 store test files and 38,800 lines, including schema dumps via `sqlite_schema`, migration rollback fixtures, `PRAGMA writable_schema`, and path-specific store helpers. Tests must move to real PostgreSQL fixtures; the old SQLite schema/migration tests are not meaningful for the new schema. Native harness/history importer tests may keep their SQLite fixtures.
- Upstream products that bundle PostgreSQL in an appliance follow two consistent patterns: the database runs as a private Unix-socket-only process with no TCP exposure (GitLab Omnibus, Floppy’s bundled image, tamp-beacon-style single images), and upgrades are owned explicitly with backups, disk-space checks, `pg_upgrade` or dump/restore, and rollback/refusal of mismatched major versions. Development wrappers usually start a child server on loopback (often port 5432 or an automatic port) and are not suitable as a security model for an automatically provisioned database.

- (2026-12-17) PostgreSQL extracts nothing from a JSON document that contains `\u0000` or half a surrogate pair anywhere, even when another key is read: `('{"a":"x\u0000y","b":5}'::json)->>'b'` fails with "unsupported Unicode escape sequence". Transcripts hold recorded tool output, so such documents exist. All SQL must read stored JSON through the function `mj_json(text)`, never by a cast.
- (2026-12-17) PostgreSQL `TEXT` refuses NUL bytes and invalid UTF-8, which SQLite stored. The connection layer of Milestone 3 must replace them with U+FFFD in string arguments, in one place. JSON text is unaffected because it escapes them.
- (2026-12-17) One `tsvector` holds at most 1 MB and stops telling word positions apart after 16383, so a long message would fail to insert or would break phrase search. Words are therefore stored in chunks in `history_message_words`. The default parser also keeps `go/internal/store/x.go` as one word where FTS5 split it, so the daemon must split text into words before handing it over.
- (2026-12-17) `ILIKE` folds case by the server's locale. `prompt_history.folded_text` holds text the daemon folded, so prompt search does not depend on the server.
- (2026-12-17) A B-tree index entry is limited to about 2.7 KB, so a longer value in an indexed column (a path, an event key, a `stable_id`) is refused. The importer must check for such values in real stores before cutover.
- (2026-12-17) pgx discards a pooled connection that is returned inside a transaction. Begin transactions through `BeginTx`, never by executing `BEGIN`.
- (2026-12-17) An error inside a PostgreSQL transaction aborts all of it, where SQLite lets the caller ignore a failed statement and go on. Milestone 3 must look for callers that do so and use `ON CONFLICT` or a savepoint. A second query also cannot run on a connection while the rows of the first are open.
- (2026-12-17) The store changes daily upstream (456 commits touched `go/internal/store` in the two weeks before this date), and `nightly.yml` releases master by itself when its gates pass. A half-finished cutover on master would reach every user.
- (2026-12-17) Far fewer statements need rewriting than the count of call sites suggests. Every SQL string literal in the production code of `store`, `history`, `controller`, `server` and `daemon` (the SQLite migration files excluded) was given `$N` placeholders and prepared against schema v1 on PostgreSQL 16. Of 1,106 whole statements PostgreSQL accepted 890. The refused 216 are mostly `INSERT OR ...` and other syntax (61), JSON functions (about 60), `text = json` comparisons against `json_each` (17), columns used under an alias or created later (12) and two-argument `max` (14). They are concentrated in `database_sessions.go` (28), `database_materialized.go` (23), `database_github_watch.go` (22), `database_mailbox.go` (12) and `database_startup.go` (10). Acceptance does not prove the same result: booleans returned where Go scans an integer, a grouped query's bare columns, and rows read without an `ORDER BY` still need the ported tests.
- (2026-12-17) A trigger can refuse what the committed-state check refused. Each write transaction collects its changed keys in a temporary table, and the writer reads them back before it commits.
- (2026-12-17) PostgreSQL's parser and stemmer differ from FTS5's, so the daemon splits and stems text itself and stores finished word lists. Search results match the old ones, except that an emoji is no longer a word.
- (2026-12-17) The secret scrub cannot be undone by `VACUUM` alone: the write-ahead log keeps old rows until it is recycled.
- (2026-12-17) PostgreSQL refuses to run as root, and Mjolnir does run as root in containers. The private server then runs as `nobody`, with the right to pass through the data directory and nothing else. Its socket goes to `/tmp` when the directory's path is too long for one.
- (2026-12-17) A private server that was killed with a shared-memory segment left behind, or whose data directory was copied, must start all the same. The mode and owner that PostgreSQL insists on are restored first; a copy made with another umask failed in CI and not for root.
- (2026-12-17) The downloaded PostgreSQL programs need glibc 2.34. On an older system the programs that are installed there are used.
- (2026-12-17) The worker links `pgx` through `buildcache`, which imports `store`.

- (2026-12-17) The reliability lab creates an empty `mj.sqlite3` to look like a machine that has run Mjolnir, and its integrity check went on passing on that empty file after the cutover. It now reads every value of every table through `mj database psql`.
- (2026-12-17) Go starts a child in the parent's memory (`CLONE_VM`) until the program runs. When the child changes its user, the kernel marks that memory, and with it the parent, as not dumpable. A daemon that runs as root starts PostgreSQL as `nobody`, so other processes without `CAP_SYS_PTRACE` could no longer read its executable or environment. `pglocal` sets the mark back after each start.
- (2026-12-17) A session reads running up to half a second before its worker's first report. A prompt that arrived in between was refused, on master too (4 of 24 loaded runs of `origin_delta_suspend.py --case history-only`, 14 of 24 on this branch). The API now holds it.
- (2026-12-17) A connection that breaks during `COMMIT` leaves the writer not knowing what the server did, which SQLite could not express. The store now notes the transaction's number before it commits, and asks with `pg_xact_status` once the old backend is gone.
- (2026-12-17) The instance identity does not name a store: a copied data directory has the same one, so a daemon could take another store for its own.
- (2026-12-17) Harnesses choose the IDs of transcript items, and some exceed what a PostgreSQL index entry holds.
- (2026-12-17) `pg_ctl` and a connection attempt do not tell whether a private server runs: after a reboot the number in `postmaster.pid` can be another program's, and a starting server does not answer yet. The process's own arguments tell.
- (2026-12-17) A test's store is about 500 files, made and removed once per test. That takes 0.2 s on Linux, up to 1 s on the hosted Windows runners, and seconds on the hosted Macs, where the `store` and `daemon` packages passed their limit of 45 minutes. Server settings do not change it. Renaming a used schema to use it again is no way out, because its functions have their `search_path` fixed.
- (2026-12-17) These scripts fail in the same way on master (b6e3573fc4) and are not evidence about the store: `delegation.py`, `startup_failure_marker.py`, `session_move.py`, `tui_quit_persistence.py`, `tui_mouse_commands.py`, `tui_components_tmux.py`, `peer_mailbox_reconciliation.py`, `resume_shared_environment.py --bare-only`, and `origin_delta_suspend.py --case untracked`.

## Decision Log

- Decision: A store has a random ID in `mj_metadata` besides its owner's identity. `store.json`, a move, a copy and an upgrade of the private server go by the ID; leadership and the workers go by the owner.
  Rationale: The owner's identity is copied with a data directory, and the question "is this the store I had" needs an answer that a copy of another store cannot give.
  Date/Author: 2026-12-17, implementation session.

- Decision: The conversion fences the SQLite file just before PostgreSQL commits, not after.
  Rationale: In between, both stores would accept work. A conversion that dies there finds its own fence and goes on.
  Date/Author: 2026-12-17, implementation session.

- Decision: A write whose outcome the server cannot tell within a minute fails with `CommitUnknown`, and a caller that would delete something afterwards keeps it. A write that has not begun waits for the server.
  Rationale: Neither "failed" nor "done" would be true. The wait covers a restart of the server, which an operator does routinely.
  Date/Author: 2026-12-17, implementation session.

- Decision: An ID of a transcript item longer than 1,024 bytes is stored as its first 64 bytes and a SHA-256 digest, by `core.TranscriptItemID` alone.
  Rationale: Every reader and writer must name the same row, and refusing the item would lose part of a conversation.
  Date/Author: 2026-12-17, implementation session.

- Decision: Root runs the private server as the owner of the data directory when that user has a name, and as `nobody` otherwise.
  Rationale: A server's files that belong to somebody else lock the directory's owner out of their own store. `initdb` refuses a user without a name.
  Date/Author: 2026-12-17, implementation session.

- Decision: LZ4 for large columns was tried and left out.
  Rationale: The conversion took 2 min 13 s instead of 2 min 43 s, but the store grew from 3.3 to 3.5 GB, and a server may be built without it.
  Date/Author: 2026-12-17, implementation session.

- Decision: `mj migrate` stops the source, fences its store and sends one copy of it, where it used to send a warm copy of `mj.sqlite3` while the source ran and only the write-ahead log after the stop. The files still go ahead of the stop. The destination loads the copy while it is fenced, puts the files in place, and rewrites and unfences the store in one transaction.
  Rationale: A PostgreSQL store has no file to copy from under a running server, and following its changes (logical replication) needs rights and settings that an existing server may not give. The cost is downtime: the source's daemon is stopped for the whole copy, which for a store of tens of gigabytes is many minutes instead of seconds. The command says so when it begins. If that hurts, the way out is to send the large append-only tables before the stop and their new rows after it.
  Date/Author: 2026-12-17, implementation session.

- Decision: A migrated store goes into the destination's private server, whatever the source used, and the migrated `config.toml` loses its `[database]`.
  Rationale: The source's server may be unreachable from the destination, and the fenced original is still in it under the same schema. `mj database move` puts it elsewhere afterwards.
  Date/Author: 2026-12-17, implementation session.

- Decision: `mj database move` copies into the new database, then switches `[database]`, then fences the old one. A copy that was never led is replaced by the next attempt.
  Rationale: At every moment one store is usable, and it is the one the configuration names.
  Date/Author: 2026-12-17, implementation session.

- Decision: Each major version of the private server has its own directory, `postgres/<major>`. A daemon that brings a newer one copies the store over and keeps the old directory for a week. An upgrade that fails leaves a marker and the old server in use until the next release of Mjolnir.
  Rationale: A copy needs no programs of both versions side by side, as `pg_upgrade` does, and the old directory is the rollback.
  Date/Author: 2026-12-17, implementation session.

- Decision: The private server has no supervisor. Any process that needs it starts it, and the last one that uses it stops it.
  Rationale: A daemon that is replaced and the one that replaces it use the server at the same time, and neither may depend on the other.
  Date/Author: 2026-12-17, implementation session.

- Decision: The store's directory records in `store.json` which store is its own, and the database records its identity. A daemon refuses a database that holds another store, and a directory without a record adopts the store it finds.
  Rationale: A wrong address must not look like an empty installation, and a replacement computer must find its sessions.
  Date/Author: 2026-12-17, implementation session.

- Decision: The private server keeps its store in the schema `mj` whatever the instance's name. On a server that someone else runs, the schema is named for the instance or the directory, or set by `[database]`.
  Rationale: The private server goes where its directory goes, so its name must not depend on where that is.
  Date/Author: 2026-12-17, implementation session.

- Decision: The work lives on the remote branch `ci/postgresql-store` and lands on master once, when the cutover is whole: Milestones 3 to 6 work and an upgraded installation converts by itself. Merge master into it often. CI runs on every push to `ci/*` branches. Push with `git push origin HEAD:ci/postgresql-store`, never to master.
  Rationale: A nightly release of a partial port would leave users with a daemon that has no store. Pushing only the unused foundation would already oblige every contributor to write each schema change twice and every CI lane to run PostgreSQL. The owner chose the branch.
  Date/Author: 2026-12-17, owner.

- Decision: Cursors that readers resume from (`api_events`, `alert_events`, `project_discovery_changes`, `activity_native_arrivals`, `mj_change_outbox`) default to `mj_next_sequence(name)`, which increments a row of `mj_sequences`. Other numbered tables use identity columns.
  Rationale: The row lock makes numbers visible in commit order and returns a rolled-back number, and the default keeps the rule in the schema instead of at each insert. The cost, one writer per cursor at a time, is what the SQLite store had.
  Date/Author: 2026-12-17, implementation session.

- Decision: Every TEXT column is `COLLATE "C"`, and foreign keys are `DEFERRABLE INITIALLY IMMEDIATE`.
  Rationale: The store's ordering must not depend on the operator's database locale. Deferrable keys let the importer load tables that refer to each other.
  Date/Author: 2026-12-17, implementation session.

- Decision: The minimum server is PostgreSQL 16, enforced by `minimumPostgresVersion`.
  Rationale: The schema's JSON checks use `IS JSON`, which version 16 added.
  Date/Author: 2026-12-17, implementation session.

- Decision: The daemon/controller store is PostgreSQL-only. There is no dual SQLite/PostgreSQL mode and no automatic fallback to SQLite.
  Rationale: The owner chose PostgreSQL-only and to migrate SQLite off; dual backends would multiply query/test/packaging work and preserve the wrong abstraction.
  Date/Author: 2026-12-16, planning session.

- Decision: Use the pure-Go `github.com/jackc/pgx/v5` driver (via `pgx/v5/stdlib` for the existing `database/sql`-shaped store layer, with direct `pgx` where pooled/connection-level features or `LISTEN/NOTIFY` are needed). Do not add a CGO dependency to `mj` or `mj-worker`.
  Rationale: Preserves cross-platform pure-Go builds and supports pooling, transactions, COPY, and Postgres protocol features.
  Date/Author: 2026-12-16, planning session.

- Decision: Build a fresh PostgreSQL schema version 1 rather than replaying the 211-step SQLite migration ladder. Each instance uses a PostgreSQL schema namespace (default `mj`, named instances get a deterministic distinct schema). Schema migrations are numbered SQL/Go migrations recorded in `mj_schema_migrations` and guarded by a PostgreSQL advisory lock. Keep the legacy SQLite ladder only inside the offline SQLite importer so old shipped stores can still be upgraded/imported without requiring an intermediate release.
  Rationale: The historical ladder contains SQLite DDL/rebuild/PRAGMA tricks not worth porting. The product requires forward upgrade from existing installs, so import still needs to read old SQLite revision states.
  Date/Author: 2026-12-16, planning session.

- Decision: Preserve stored JSON payload columns as `TEXT` to keep byte-exact serialized JSON semantics and digest/hash behavior; port queries to PostgreSQL JSON/JSONB expressions or explicit helper SQL rather than adding SQLite compatibility functions. Use `BIGINT` for SQLite `INTEGER` columns to preserve 64-bit range, `BYTEA` for BLOB columns, and explicit ordering columns where SQLite `rowid` order is relied on.
  Rationale: Avoids semantic drift in JSON round-tripping and hidden dialect emulation; explicit columns make ordering visible and portable.
  Date/Author: 2026-12-16, planning session.

- Decision: Use PostgreSQL-durable triggers plus a per-connection temporary capture table (gated by a session setting) to collect changed record keys inside each write transaction, validate/publish changed records before commit, and write durable outbox rows in the same transaction. Local writer publication remains an optimization/cache; other daemons consume the durable outbox/change feed. Use serialized sequence allocator rows for commit-ordered event cursors.
  Rationale: Preserves the existing commit-time validation/publication guarantee without SQLite hooks, and is safe for multiple writer processes.
  Date/Author: 2026-12-16, planning session.

- Decision: The first PostgreSQL release runs one active daemon leader per store using a PostgreSQL advisory lock/session lease; additional daemon processes wait or serve no work until leadership changes. Add lease/epoch tables and multi-writer-safe mutations now, but keep active-active session routing, background-job partitioning, worker network transport, and shared artifact storage as a follow-up plan.
  Rationale: Preserves current in-memory actor/cache correctness while making the database and mutation layer ready for multiple daemons.
  Date/Author: 2026-12-16, planning session.

- Decision: Two onboarding paths share one validation/migration layer. External PostgreSQL is configured by secret/env DSN (or a dedicated setup form); Mjolnir never modifies its server config or upgrades its server. Managed-local PostgreSQL uses Mjolnir-pinned server binaries per supported platform, a dedicated data directory, generated credentials, private Unix socket with `listen_addresses = ''` (loopback-only with generated credentials only where platform IPC requires it), no default/trust auth, no wildcard listener, and Mjolnir-owned backups and minor/major upgrades.
  Rationale: The owner explicitly requires both cases and rejects a default network-accessible database. Managed mode must avoid relying on system packages whose upgrades we do not control.
  Date/Author: 2026-12-16, planning session.

- Decision: Keep worker `relay.db`, native harness SQLite files, and artifact files outside PostgreSQL for this plan. New database references to artifacts must use opaque keys/locators; do not add new `sessions/` filename assumptions.
  Rationale: The worker journal is a data-plane/target-local durability format, and artifact migration is a separate multi-daemon/shared-storage project.
  Date/Author: 2026-12-16, planning session.

- Decision: Deployment configuration stores non-secret settings in `config.toml` and database credentials in a secret reference, `MJ_DATABASE_URL`, or `MJ_DATABASE_URL_FILE`. Logs and errors must redact DSNs/passwords.
  Rationale: Avoid writing database passwords into plaintext config and keep deployment/secret injection comparable to existing tokens.
  Date/Author: 2026-12-16, planning session.

- Decision: The first run asks nothing about PostgreSQL, and `mj database move` is the only way to name an existing server besides editing the configuration.
  Rationale: The private server needs no answer from anybody, and a second flow in the first-run screens would do what the command does already, including before there is a store. Discovery of local servers was left out: a server that happens to run is no sign that Mjolnir should use it.
  Date/Author: 2026-12-17, implementing session.

- Decision: The release packages carry nothing for PostgreSQL: no programs and no licence notices, and `containers/Containerfile.daemon` stays as it is.
  Rationale: Mjolnir downloads the programs from their publisher at the first start and checks their digests. The archive brings its own licence texts. Nothing of it is distributed with Mjolnir.
  Date/Author: 2026-12-17, implementing session.

## Outcomes & Retrospective

The daemon runs on PostgreSQL, on a server of its own or on a given one, and converts an earlier release's store at its first start (2026-12-17). What is left is listed under Progress; nothing is on master yet. The expected outcome is a repository where:

- the daemon requires a PostgreSQL connection and has no SQLite daemon-store fallback;
- an existing `mj.sqlite3` installation converts through an offline, verified importer and cannot be reopened by the old build after cutover;
- a non-technical user can choose an automatic, private, local-only PostgreSQL setup while an operator can select/detect an existing PostgreSQL server;
- Mjolnir owns PostgreSQL server upgrades for managed-local clusters and owns schema migrations for all deployments;
- one daemon leader runs safely today while the schema, outbox, event sequencing, and lease primitives support multiple daemons later.

Lessons and deviations will be recorded here as implementation proceeds.

## Context and Orientation

Mjolnir is a Go program under `go/`. `go/cmd/mj` and `go/cmd/mj-worker` build the client/daemon binary and the session worker. The daemon (`mj daemon-run`; `go/internal/daemon` over `go/internal/controller`) is the control plane: it owns the store, session records, lifecycle operations, HTTP API (`go/internal/server`), review orchestration, and client attachments. A worker (`go/internal/worker`, launched locally/over SSH/in a container target) runs the agent process and owns its on-target durable relay journal `relay.db` and the live session actor state. The client (`go/internal/cli`, TUI/desktop/web UI) starts or connects to the daemon.

The daemon’s store package is `go/internal/store`. Key current pieces:

- `database_schema.go`: defines `Connection` (a pinned SQLite connection), `Transaction`, `Queryer`, `DatabasePath()` returning `<data>/mj.sqlite3`, `openReader` connection pooling keyed by file path with `PRAGMA data_version`/inode checks, `verifiedSchemas`, schema compatibility checks, and `migrateSchema` from schema version 1/33/185 to current version 211. `database_legacy_schema.go`, `database_migrate.go`, and `database_migrate_rewrite.go` contain legacy SQLite migration logic.
- `data/database/baseline.sql` and the other embedded SQL files define the revision-185 baseline plus later migration SQL in Go. The final schema has on the order of 130 tables, two FTS5 virtual tables, and dozens of triggers.
- `database_writer.go`: `DatabaseWriter`, the process-wide FIFO write lane, `DatabaseWriterExecute`/`DatabaseWriterEnqueue`, prompt-history fence, schema compatibility check before jobs, and shutdown draining.
- `database_committed.go`: `writerOperation`, `beginOperation`, `observeConnection`, temporary triggers calling `mj_changed_record`, commit/rollback hooks, `commitChecked`, `changedCommittedState`, and immutable `CommittedState` publication/watch.
- `database_events.go`: durable `api_events` table, `sqlite_sequence` latest cursor, `LastInsertId` sequence assignment, activity projection, and pruning.
- `database_schema_test.go` and many other `*_test.go` files test the SQLite schema/migrations/queries using temporary files and `MJ_DATA_DIR`-style fixtures. `database_test_fixtures.go` bootstraps test stores.
- `go/internal/history/query.go` and `go/internal/history/view.go` query the main store through `store.Queryer` using FTS5 `MATCH`, `rank`, `snippet`, and `highlight`; `go/internal/store/database_prompts.go` queries `prompt_history_text` with FTS5 trigram behavior.

Daemon startup and deployment state:

- `go/internal/daemon/daemon_process_run.go` (`RunDaemonProcess`) creates the data directory, takes `daemon-store-fence.lock`, calls `ControllerStoreGuardAcquire`, then `guard.StartDatabaseWriter()`, loads config (`go/internal/core/config_loading.go`, `config.go`), runs startup recovery, opens listeners, and serves. It publishes local metadata (`daemon.json`, API endpoint) and participates in daemon handoff/upgrade admission.
- `go/internal/controller/controller.go` (`ControllerStoreGuard`) holds the per-data-dir `controller.lock` with an exclusive file lock and stores `instance-identity`; it starts the database writer. `core.EnsureInstanceIdentityAt` in `go/internal/core/config_loading.go` seeds/validates that identity. `database_store_fence.go` and `mj daemon fence/unfence` fence moved/copy stores.
- `go/internal/core/config_layout.go` enumerates the data and config directory layout: `mj.sqlite3` (+WAL/SHM), `tool-details/`, `sessions/` archives/attachments, `session-mirrors/`, `workers/`, `profiles/`, `projects/`, logs, `daemon.json`, locks, `api-token`, `phone-cookie-key`, `phone-cookie-revocations.json`, `web-push-vapid.pk8`, `instance-identity`, and config `config.toml`/`secrets.toml`. The store keeps some artifact columns as bare filenames relative to the data directory (for example checkpoint archive paths resolved under `sessions/`).
- Instance secrets/keys: API token is loaded/minted from a data-directory file in `go/internal/server/server_api_token.go`; cookie signing/revocations and VAPID keys are also data-directory files. These must be shared across daemons or moved to a shared secret source for multi-daemon operation.
- First-run setup and environment discovery live in `go/internal/setup` (`setup_startup.go`, `setup.go`, `setup_machines.go`) and are invoked by the CLI/TUI/desktop flows. `mj doctor` checks prerequisites in `go/internal/setup/doctor.go`; `go/internal/cli/main.go` wires setup/doctor/daemon commands and client-side daemon auto-start/replacement.
- Install/build/test entry points are `scripts/install.sh`, `install.sh`, `install.ps1`, `go/scripts/build.sh`, `go/scripts/go-dev`, `containers/Containerfile.daemon`, and `.github/workflows/*.yml` (Linux race tests, macOS/Windows nightly lanes, release workflows). `go/go.mod` is pure Go (`CGO_ENABLED=0` for `mj`/`mj-worker`).

Terms used in this plan:

- “Daemon store” means the normalized controller database currently in `mj.sqlite3`; it becomes a PostgreSQL schema/database.
- “Managed local PostgreSQL” means Mjolnir ships/pins a PostgreSQL server binary, creates and owns a private data directory and local-only endpoint, and manages its start/stop/backup/upgrade lifecycle.
- “External PostgreSQL” means a server the operator supplies (local install, managed service, or cluster); Mjolnir only connects and creates/uses its own schema/database within it.
- “Change feed/outbox” means a durable table of committed changes used to wake/update caches and other daemons; `LISTEN/NOTIFY` alone is not durable and is only a latency hint.
- “Leader lock” means a PostgreSQL advisory lock or lease held by the one daemon currently allowed to serve and own startup recovery/background loops.
- “Schema revision” is the integer version of the PostgreSQL daemon-store schema (`mj_schema_migrations`), with a compatibility floor recorded in `mj_metadata`; it is independent of the removed SQLite revision 211 numbering.

## Plan of Work

Implement in milestones that can each be tested and committed independently. Do not attempt to edit every store file before the connection/schema foundation exists; keep a compiling branch at each milestone.

### Milestone 1: PostgreSQL connection foundation and test harness

Add `github.com/jackc/pgx/v5` to `go/go.mod`. Create a PostgreSQL connection layer in `go/internal/store` that exposes a `Database` handle owning a `*sql.DB` backed by `pgx/v5/stdlib` (or a pgx pool wrapped in `database/sql` as appropriate), configured with a DSN, schema search path, pool limits, and redacted error handling. Define `store.PostgresConfig{URL string, Schema string, ...}` and `store.OpenDatabase(ctx, cfg) (*Database, error)` plus `Migrate(ctx) error`, `CheckSchema(ctx) error`, and `Close() error`. Keep the existing `Connection`, `Transaction`, `Queryer` method shapes where practical so the many store functions change calls only where SQLite semantics required it. Replace the pinned-file `OpenConnection`/`openReader` path pool with pooled PostgreSQL connections; remove inode/WAL/data_version schema-cache logic. Keep package-level convenience functions for the daemon’s one installed database while adding explicit `*Database`/`Queryer` entry points for tests, importer, and setup. Each instance uses a PostgreSQL schema; set the schema search path on every connection and serialize schema name safely. Add a `store/storetest` (or similarly named shared test helper package justified by cross-package use) that creates a unique schema for each test against `MJ_TEST_DATABASE_URL`, applies migrations, and drops it on cleanup; tests must not share mutable state across packages or parallel tests. If a local PostgreSQL service is unavailable, tests must fail with a clear instruction rather than silently skipping the store port. Add a helper script or documented environment setup for local/CI PostgreSQL (support a current local PostgreSQL cluster and CI service containers; no production behavior depends on the helper).

Acceptance for this milestone: a test opens a real PostgreSQL database, creates a schema, runs a trivial migrated table/query, and drops the schema; existing packages compile with the new connection layer where touched.

### Milestone 2: PostgreSQL schema v1 and migration ownership

Create the PostgreSQL schema files under `go/internal/store/data/database/postgres/` (or `go/internal/store/postgres_migrations.go` with embedded SQL; choose one owner and keep it tidy). Define schema version 1 with all tables currently in the revision-211 SQLite schema, using PostgreSQL DDL:

- `TEXT` payload columns stay `TEXT`; map SQLite `INTEGER` to `BIGINT` (except where a small enum/check pattern clearly benefits, but keep Go scanning compatible); map `BLOB` to `BYTEA`; map `REAL` to `DOUBLE PRECISION`; preserve JSON validity/semantic CHECKs through explicit SQL or remove/replace SQLite-only checks if application validation owns them; add equivalent `CHECK`/`UNIQUE`/`FOREIGN KEY` constraints and indexes.
- Convert identity/autoincrement primary keys to `BIGINT GENERATED BY DEFAULT AS IDENTITY` or explicit sequence-backed columns; audit every code site using `LastInsertId` and change it to `INSERT ... RETURNING ...` with `QueryRow` (`database/sql` pgx does not implement `LastInsertId`).
- Add explicit monotonically ordered columns for every query depending on SQLite implicit `rowid` order (sessions, environments, notices, child/timeline tables, migration/import order); preserve insertion order during import. Do not rely on PostgreSQL `ctid`.
- Port business triggers from SQLite to PostgreSQL trigger functions (foreign-reference validation, cleanup on session destroy, projection/stream side effects, report marks, etc.), and avoid embedding evolving enums in hard CHECK lists. Add an explicit check/test for every ported trigger's behavior.
- Create schema metadata tables: `mj_metadata` (singleton store id, instance name, schema revision, minimum compatible revision, timestamps), `mj_schema_migrations`, `mj_change_outbox` (monotonic durable change keys/events), `mj_leases` (resource kind/id, owner, epoch, acquired/expires timestamps), and a serialized sequence allocator table for durable event cursors. Store the old `instance-identity` value into `mj_metadata.store_id` on import/upgrade, and generate one on fresh provision; local data-dir copies share that identity.
- Replace FTS5 virtual tables with PostgreSQL search structures: a history message `tsvector` column/GIN index using an English stemmer configuration plus a stored/searchable text representation sufficient for ranking and snippets, and a prompt-history trigram index/columns using `pg_trgm` (or equivalent verified behavior) for substring/trigram matching. Ensure `pg_trgm` (and any other extension) is listed in startup validation and schema setup; keep queries in `history` and `store` behind the same interface behavior.
- Provide an idempotent migration runner that takes a PostgreSQL advisory lock, reads `mj_schema_migrations`, applies pending migrations in transactions, updates revision/compatibility metadata, refuses a database whose revision is newer than the binary or below the supported compatibility floor, and leaves a clear error. Do not keep the 211-step SQLite ladder as the PostgreSQL migration system. Keep SQLite legacy migration code isolated under the future importer package (Milestone 5 below) only for reading old raw SQLite stores.

Acceptance for this milestone: a fresh PostgreSQL schema can be created and migrated under concurrency from two processes without duplicate/failed migrations; expected tables/constraints/indexes/triggers/FTS indexes exist; schema tests run against PostgreSQL rather than `sqlite_schema`.

### Milestone 3: Port store SQL and writer/change-feed semantics

Port the store query surface methodically, using grep/scripts for inventory and reviewing every modified file. Do not add a SQLite dialect emulation layer or SQLite-compatible SQL functions. Work in groups: sessions/state/materialized data, workspaces/client state, events/usage/history, mailbox/subagents/reviews/decisions, GitHub/web-push/projects/environments/workspaces/usage, then remaining files.

Required transformations:

- Convert `?N` and bare `?` placeholders to PostgreSQL `$N`, preserving argument order for repeated/bare placeholders; dynamic fragments built by string concatenation must use safe fixed fragments and explicit placeholder numbering.
- Rewrite `INSERT OR IGNORE`/`INSERT OR REPLACE` to `INSERT ... ON CONFLICT ... DO NOTHING/DO UPDATE`; rewrite upserts to PostgreSQL syntax; remove SQLite `STRICT`/`WITHOUT ROWID`/table-rebuild tricks.
- Rewrite SQLite JSON calls (`json_extract`, `json_type`, `json_valid`, `json_each`, `json_object`, `json_array`, `json_quote`, `json_set`, `json_remove`, `json_array_length`, `typeof`, `IFNULL`) to PostgreSQL JSON/JSONB expressions/functions or explicit SQL helpers with equivalent null/type semantics. Preserve stored JSON byte text. Test null-vs-missing, arrays, integer/text/bool type predicates, ordering, and mailbox safety predicates.
- Rewrite `GLOB`, `substr`/`group_concat`/`instr`/`randomblob`/`strftime`/`julianday`/`datetime`/`unixepoch`/`printf` uses to PostgreSQL equivalents only where runtime code needs them; migration-only SQLite functions disappear with the old ladder. Convert multi-statement `Exec` batches into separate statements/transactions; pgx extended protocol will not accept arbitrary multi-statement prepared batches.
- Audit every sequence/cursor: replace `sqlite_sequence` reads and `LastInsertId` usage with `RETURNING`, explicit identity sequences, and an allocator row locked inside the event-inserting transaction so `api_events.seq` (and other monotonic cursors) allocate in commit order across concurrent writers. Preserve pruning semantics (cursors never move backward).
- Implement PostgreSQL connection change capture and publication replacing `database_committed.go`’s SQLite triggers/hooks. Prescribed design: each writable `Connection` creates a transaction-safe temporary capture relation (per connection) and enables a session setting; permanent row-level triggers on the observed tables check that setting and insert `(kind, key)` hints plus notify the local wrapper; before commit the wrapper reads/clears the transaction’s keys, runs `changedCommittedState` inside the same transaction, refuses/rolls back invalid state as today, writes the durable `mj_change_outbox` rows (one per changed key or batch row) in that transaction, and commits. Rollback naturally clears temporary keys. After commit publish local immutable state/wakes; expose a durable outbox poller + `LISTEN/NOTIFY` hint so future daemons can apply/rebuild caches from committed changes. Remove SQLite driver hooks and `mj_changed_record` registration. Preserve the existing “commit may have occurred, do not replay” safety and prompt-history fence semantics; make prompt fences DB-visible or synchronous.
- Audit mutations for multi-writer safety now: add `SELECT ... FOR UPDATE`, per-session/per-operation PostgreSQL advisory transaction locks, unique constraint/idempotency keys, or generation CAS where read-modify-write/check-then-insert logic depends on serialization; add a retry wrapper for SQLSTATE serialization/deadlock (`40001`/`40P01`) that reruns the whole transaction closure only when the operation is safe to retry. Never replay an operation with ambiguous commit state or external side effects. Keep the single writer FIFO as an ordering/throughput optimization for the active daemon leader, not as the correctness mechanism.
- Port `store`/`history` search code to the new FTS/trigram implementation preserving exact query/filter/pagination/snippet/highlight behavior expected by API/TUI goldens and tests. Rebuild indexes on import.
- Update connection cleanup/error handling for PostgreSQL errors (unique/constraint/FK violations, serialization errors, connection loss, pool shutdown); remove SQLite `IsBusyError`/WAL/log-specific code paths. Ensure DSNs/passwords are redacted in all logs and errors.

Acceptance for this milestone: store query tests pass against PostgreSQL; concurrent SQLite-style serialization assumptions are removed or protected by explicit locks/constraints; committed-state publication rejects/rolls back invalid state and works with two writer connections; all history/prompt search behavior is verified by tests/goldens.

### Milestone 4: Daemon, leader coordination, config, and instance state

Update `go/internal/core` and `go/internal/daemon`/`controller`:

- Add a versioned `[database]` config section (non-secret connection pieces/secret reference) and `MJ_DATABASE_URL`/`MJ_DATABASE_URL_FILE` resolution. Bump config schema version per repository rules and migrate old config documents safely. Store URL/password through the existing secret-reference mechanism or environment; never write a password to `config.toml` from UI; redact DSNs in `String`/logs/errors. Document instance-to-schema mapping.
- Replace the file-based store guard/leader ownership with a PostgreSQL-backed leader lock in the daemon startup path (`ControllerStoreGuard`/`RunDaemonProcess`): acquire a session advisory lock or lease row with heartbeat/fencing before opening migrations/starting writer/background loops/serving. Keep local data-dir lock(s) where needed for local artifact/worker safety; split file lock vs database leader responsibility cleanly. A second daemon for the same store must wait/standby or exit cleanly without running migrations, recovery, or singleton pollers. Release on graceful shutdown/crash; ensure startup retries connection/leader acquisition with clear progress logs and readiness false until acquired.
- Run SQLite startup schema checks/migration calls replaced by Postgres migration/advisory-lock/compatibility checks. Keep forward migrations and compatibility floor semantics; old binary must refuse newer schema. Update handoff/upgrade admission to handle leader replacement (local daemon replacement still handoff; external deployment pod replacement acquires leader after old exits). Keep upgrade work bounded/admitted as today.
- Move shared values out of data-dir-only files or make them shared: store API token, cookie key/revocations, VAPID key/instance identity/daemon metadata as appropriate. Decide which stay local deployment secrets vs move to `mj_metadata`/shared config; for single-active-daemon deployments using a persistent volume they may remain files, but document and implement stable handling so an ephemeral pod does not mint new tokens/cookie/VAPID keys. Ensure `mj daemon status`, `mj doctor`, and startup errors report database reachability/schema/leader status without leaking credentials.
- Update store fence/instance migration semantics: `mj daemon fence`/`unfence` and local data-dir migration cannot fence a shared PostgreSQL database by copying `mj.sqlite3`; either retire DB-store fencing or redefine it for artifact/local-store migration, and keep explicit errors for unsupported operations. Update `mj migrate`/migrate-transfer code paths that assume a SQLite file (check `go/internal/controller/migrate*.go`, `database_store_fence.go`, `core/storage.go`) so no path tries to copy/open `mj.sqlite3` as the daemon store.

Acceptance for this milestone: daemon starts against external PostgreSQL, migrates, acquires leader, serves existing API/CLI behavior; second daemon against same DSN does not duplicate work; restart/handoff works; missing/unreachable/incompatible DB gives actionable error and readiness false.

### Milestone 5: Offline SQLite importer and cutover

Add an explicit offline command and library path (for example `mj db migrate-from-sqlite` or `mj postgres import-sqlite`) with a non-interactive form and setup-flow invocation:

- Read the existing SQLite store from a data directory while no daemon owns it. Use the existing file lock/fence guard to refuse a live daemon. Accept only SQLite stores within the supported old revision range; to support skipped releases, keep a legacy-only copy of the SQLite read/migration ladder needed to bring old stores to the last SQLite revision (or read the baseline plus apply the existing ladder) separated from the new daemon store; do not open the legacy SQLite store after successful cutover.
- Require/verify the target PostgreSQL database/schema is empty or a verified Mjolnir schema; apply PostgreSQL schema migrations first under advisory lock.
- Import all tables in dependency order (or within controlled FK deferral), preserving IDs, text/blob values, JSON bytes, timestamps, and all monotonic counters/sequences (`api_events.seq`, `alert_events.sequence`, `role_assignment_changes.id`, prompt/history IDs, decision card sequence, etc.). Map old `instance-identity` into `mj_metadata.store_id`. Rebuild all FTS/trigram search indexes and validate counts. Keep artifact files (checkpoints, attachments, `.mjtd`, mirrors) in place; verify DB rows referencing them resolve under the unchanged data directory; use opaque locator handling where refactoring is needed.
- Run verification queries/checksums (row counts, JSON validity, FK checks, sequence frontiers, search smoke test) before committing cutover. Record a durable migration marker in the data directory (and/or `mj_metadata` fields) identifying the PostgreSQL store/schema and timestamp; keep a backup of the SQLite file unless the user opts out; clean up WAL safely; on failure roll back/drop the newly created PostgreSQL schema/database or leave it clearly marked for retry, never partially activate a store.
- Once a data directory is marked migrated, the new daemon must refuse to open the old SQLite store and must use the configured PostgreSQL DSN; keep the SQLite file solely as backup. During automated app upgrade, detect an existing SQLite store and run the importer under the same maintenance/leader sequence, with no requirement to install an intermediate release, and require a configured/provisioned PostgreSQL target.

Acceptance for this milestone: a fixture at an older shipped SQLite revision imports to PostgreSQL, all API/history/session reads match expectations, sequences never move backward, failure rolls back/cleanup, and the old SQLite file is no longer opened by the new daemon after cutover.

### Milestone 6: Managed-local PostgreSQL, existing-PostgreSQL onboarding, and upgrades

Implement the two onboarding paths and owned lifecycle.

Managed-local distribution and lifecycle:

- Pin one supported PostgreSQL major/minor version in a single owner constant/manifest for each release. Package/install PostgreSQL server binaries per supported platform alongside release artifacts (do not rely on system package installations for managed mode, because external package upgrades would violate our upgrade ownership). Keep the Go binaries pure Go; verify downloaded/shipped artifacts with pinned checksums/signatures and update `licenses/`/third-party notices and release publication scripts as required by repository policy. Support Linux amd64/arm64 and macOS as first-class; implement a loopback-only fallback with generated credentials where private Unix sockets are unavailable/unsuitable (for example Windows), never a wildcard listener.
- Add a package such as `go/internal/pglocal` and internal CLI subcommands for managed setup/status/start/stop/backup/upgrade plus a small supervisor process or OS-service integration that owns the PostgreSQL lifecycle independently of daemon handoff. Use a dedicated data directory under the Mjolnir data layout, owner-only permissions (`0700`), private socket directory (`0700`), `listen_addresses = ''` when using Unix sockets, generated role/database/credentials, only local socket access, no default/trust auth, and no network-wide bind. The supervisor must start PostgreSQL before the daemon, detect/restart crashes, cleanly stop in reverse order, prevent two servers using one data directory, and refuse an empty/missing or unrecognized data directory after initialization.
- Implement backup/restore helpers and upgrade orchestration: quiesce daemon, stop PostgreSQL, verify disk space/capacity, take a verified backup/snapshot, install pinned new binaries, run `pg_upgrade` or logical dump/restore for a major upgrade into a new versioned data directory, preserve old directory/version until verification, start new server, run schema migrations under advisory lock, start new daemon, verify health, then clean up after grace period. Record durable upgrade state/markers so crashes resume safely and old binaries/servers cannot open a newer data directory; refuse mismatched major versions rather than silently starting or downgrading. Mjolnir owns minor and major PostgreSQL upgrades in managed mode.
- Provide platform setup/installer integration so interactive local installation can choose the default managed mode without the user knowing PostgreSQL concepts. Keep headless/container deployments non-interactive and DSN-injected; the daemon never calls a package manager or starts a local database unless managed mode is configured/owned by the supervisor.

Existing-PostgreSQL onboarding:

- Add a setup/install/doctor flow that accepts a full DSN or separate fields (host/socket, port, database, user, password/secret reference, TLS/CA settings), plus optional discovery of common local servers/`PG*` env. Probe with `pgx`, validate supported PostgreSQL version, TLS, required extensions, schema/DDL/migration privileges/advisory locks, and classify target state (empty/dedicated schema, existing Mjolnir database to adopt/upgrade, unrelated objects to refuse). Offer creating a dedicated database/schema/role when permitted; otherwise show exact requirements/SQL for an administrator. Never modify the existing server's network/TLS configuration or upgrade its server.
- Store chosen settings securely; invoke schema migration + SQLite importer path when an existing SQLite data directory is detected; show clear recovery/retry paths for connection/auth/version/extension/permission/disk errors. Integrate into `go/internal/setup` first-run state machine, CLI (`mj setup`/`mj doctor`/`mj daemon status`), TUI/web/desktop setup UI where present, and localization catalogs. All new user-facing strings must be localized and catalogs updated per repository guidance. Non-interactive daemon startup must fail clearly and stay unready when database configuration is absent/invalid, without prompting.

Acceptance for this milestone: an interactive fresh install can choose automatic private local PostgreSQL with no manual PostgreSQL knowledge; an operator can select/detect an existing PostgreSQL and initialize/migrate it; the managed server has no network listener, private permissions/credentials, survives daemon handoff, upgrades major/minor versions with backup/rollback safety, and refuses mismatched versions; external mode leaves server lifecycle/upgrades alone and validates compatibility.

### Milestone 7: Remove SQLite daemon store, update tests, CI, packaging, and docs

- Delete or bypass the SQLite daemon-store code paths (main `Connection` file implementation, SQLite schema/migrations/baseline, WAL/fence file paths, `sqlite_sequence`/observer hooks) after PostgreSQL paths are verified. Keep only the isolated legacy SQLite reader/importer needed for cutover and the non-daemon SQLite users (worker relay DB, native harness/checkpoint/import readers). Keep `modernc.org/sqlite` dependency if any remaining package needs it; ensure `mj`/`mj-worker` stay pure-Go cross-compilable.
- Rewrite store tests/fixtures to run against real PostgreSQL using unique schemas and the shared test helper; remove SQLite-only schema equality/migration-internals tests for the daemon store and port behavioral coverage. Keep/add integration tests for importer, change feed, concurrent writers, leaders, triggers, FTS, onboarding, managed-local lifecycle, and upgrade markers. Follow repository testing guidance (golden/e2e/integration/tricky-condition tests; no trivial unit tests). Use isolated `--instance` / temp data directories for tests that run real binaries and stop test daemons afterward.
- Update CI workflows (`go.yml`, macOS/Windows lanes, release workflows) to provide a real PostgreSQL service/installation for tests, including cross-platform compilation/vet checks and any managed-local integration tests on Linux; update release packaging/checksums/notices and `containers/Containerfile.daemon` only as needed for the new DB client and managed artifacts. Update human documentation (installation, configuration, durability/upgrades, security, troubleshooting) and agent-facing references where relevant; do not put ExecPlans in `docs/`.
- Remove obsolete SQLite file migration/transfer behavior that no longer makes sense while preserving artifact/worker transfer where still used. Ensure `mj daemon fence`/migration commands either work on the remaining file artifacts with clear semantics or fail with explicit guidance, never silently treating a PostgreSQL store as a copyable file.

Acceptance for this milestone: repository-wide formatting/vet/lint/tests pass with PostgreSQL available; Linux race tests and macOS/Windows vet/build lanes pass; no production daemon path references `mj.sqlite3` as the store; only intended SQLite readers remain; release artifacts include pinned PostgreSQL server distributions and checksums/licenses.

### Milestone 8: Final validation, rollout, and handoff

Run the full validation sequence appropriate to the final change set, record outputs in this plan, update documentation/decision log, and follow repository commit/push rules. Confirm the multi-daemon follow-up prerequisites are documented: durable outbox/notifications, transaction-safe writes, lease/epoch tables, store identity, schema/migration lock, and artifact locator abstraction. Do not claim active-active multi-daemon support in this plan; the follow-up plan must implement session ownership/routing, background work leasing, worker reachability, shared artifact storage, and distributed upgrade handoff.

## Concrete Steps

Work from the repository root. Do not touch unrelated working-tree changes (there may be an existing modified `mise.lock`; stage only files changed for this work). Run Go tests outside the restricted sandbox because the suite uses sockets/loopback and real processes; use `go/scripts/go-dev` for fast inner-loop build/vet/test checks, and plain `go`/`golangci-lint`/release scripts for final checks. Clear `MJ_CONFIG_DIR`/`MJ_DATA_DIR`/`MJ_SESSION_ID` overrides when invoking an isolated `mj --instance <name>` so tests never hit a live default instance.

1. Provision a local/CI PostgreSQL for development, for example via the host's PostgreSQL service or a disposable container, and set a URL in the environment for tests, such as `MJ_TEST_DATABASE_URL=postgres://mj:mj@127.0.0.1:5432/mj_test?sslmode=disable`. Create a dedicated test database/role; do not point tests at an important database. Add the test harness under `go/internal/store` (and its shared helper) before porting queries so each test owns an isolated schema.

2. Add `pgx/v5` with `go get github.com/jackc/pgx/v5` from `go/`, verify `go mod tidy`, and run the fast package tests:

    go/scripts/go-dev build ./...
    go/scripts/with-test-postgres.sh go/scripts/go-dev test ./internal/store -count=1

   Expect compilation success and store tests actually executing against PostgreSQL (a missing database URL must fail clearly, not silently skip).

3. Build schema v1 and implement the migration runner/leader lock/config plumbing before porting broad queries. Keep changes compiling per package; add focused PostgreSQL tests at each step. Use `gofmt` on changed files and `go/scripts/go-dev vet ./internal/<pkg>` as you go.

4. Port store SQL in bounded groups and run package tests after each group. Use the old tests as behavior specs, converting SQLite fixtures to PostgreSQL fixtures with real fixture data. Run `go/scripts/go-dev test ./internal/store ./internal/history ./internal/controller ./internal/daemon ./internal/server -count=1` regularly, and expand to cross-platform vet/build:

    go/scripts/go-dev vet ./...
    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...

5. Implement the importer and test it against real old SQLite fixture databases checked in under store testdata (or generated from the legacy ladder) before deleting the daemon SQLite paths. Exercise success, retry/rollback, version too new/old, invalid JSON/FK failure, and marker behavior.

6. Implement external setup and managed-local lifecycle; test managed-local against real PostgreSQL binaries with a temporary data directory and OS user/process constraints, verifying no TCP listener and correct socket permissions. Update localization catalogs with:

    go -C go/scripts/l10ncheck run . -update ../..
    npm --prefix web run l10n -- --update

   Fill every new catalog entry according to the repository glossary; CI fails on empty entries.

7. Before finalizing, run the full relevant validation (with PostgreSQL available):

    go/scripts/go-dev test ./... -count=1
    go/scripts/go-dev vet ./...
    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...
    cd go && golangci-lint run ./...
    cd .. && go/scripts/build.sh

   Also run the repository-prescribed e2e/golden tests for changed CLI/setup/TUI/web surfaces using isolated instances. If a full race run is required by the final workflow, follow repository instructions rather than running the whole module under `-race` locally unnecessarily.

8. Until the cutover, push only to `ci/postgresql-store` (see the Decision Log). Keep this plan's `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` current at every stopping point, commit each coherent validated milestone, and push the final commits to master per repository git rules (merge upstream if push is rejected; do not rebase or branch).

## Validation and Acceptance

A human or agent can verify the finished work with these observable checks:

- Fresh external-PostgreSQL setup: configure `MJ_DATABASE_URL` to an empty dedicated schema/database, run the daemon, and observe schema creation/migration under an advisory lock, leader acquisition, successful HTTP API/TUI session creation, and persistence across daemon restart. `mj doctor`/`mj daemon status` report database connectivity/schema/leader state without exposing passwords. A second daemon process against the same store does not run migrations/pollers/actions concurrently; it waits or reports no leadership cleanly.
- Existing-PostgreSQL setup: the setup/install flow detects or accepts a DSN/fields, validates version/extensions/permissions/TLS, offers only safe create/select operations, refuses an unrelated schema, and never edits server config/network listeners or upgrades the existing server.
- Managed-local setup: choose automatic setup; verify a private cluster is initialized under the data directory with owner-only permissions and a Unix socket (no TCP listener visible from the host), generated non-default credentials/roles, automatic supervisor start/stop/restart, and automatic daemon startup on subsequent `mj` invocations. Verify a daemon handoff/restart does not kill the database, and a daemon crash or database crash is recovered/restarted with clear logs.
- Upgrades: simulate a managed-local PostgreSQL minor and major version upgrade from an older pinned release; observe backup creation, quiesce/stop, `pg_upgrade`/restore, schema migration under lock, health verification, cleanup, and rollback/refuse behavior on missing volume/mismatched version/failed upgrade. Verify an app update applies schema migrations forward without manual steps, and a binary older than the schema refuses to serve.
- SQLite cutover: take a data directory with a real legacy `mj.sqlite3` at an older supported revision, stop/fence the old daemon, run the importer against an empty PostgreSQL target; observe preserved sessions/workspaces/messages/history/FTS search/sequences/settings/instance identity, verified counts/FK/JSON, a durable migrated marker and SQLite backup. Starting the new daemon uses PostgreSQL only; the old SQLite file is not opened as the store; failure mid-import leaves the target/source safe and retryable.
- Multi-daemon prerequisites: verify committed-state change capture works with two concurrent PostgreSQL writer connections (changes observed, invalid state rolled back, no lost/out-of-order durable event cursors); verify `mj_leases`/outbox/sequence allocator primitives are in schema and single-daemon leader failover works. Confirm documentation explicitly marks active-active daemon routing/worker transport/shared artifacts as future work.
- Tests: real PostgreSQL-backed store/controller/daemon/server/history tests pass, new importer/onboarding/managed-local/upgrade/concurrency tests pass, macOS/Windows compile/vet lanes pass, l10n catalogs are complete, formatting/vet/lint pass, and release artifacts include pinned PostgreSQL distributions with checksums and updated third-party notices/license material.

## Idempotence and Recovery

Schema migrations are idempotent per recorded revision and always run under a PostgreSQL advisory lock; a crash before a transaction commits leaves the previous revision, and a crash after commit records the revision so retry skips it. Refuse to run an older binary against a newer schema; never auto-downgrade. The importer operates on a stopped/fenced source and an empty/verified target, keeps the original SQLite file/backup, verifies before writing the migrated marker, and can drop/recreate an unactivated target schema on failure; no dual-write or partial cutover is allowed. Managed-local setup is resumable from setup state; an existing partial data directory is validated before reuse, never silently deleted, and a mismatched/incomplete cluster causes a clear refusal with recovery guidance. Managed upgrades use versioned data directories, durable operation markers, pre-upgrade verified backups, disk-space checks, and rollback to the old version/server before schema cutover; cleanup of old directories happens only after verified healthy startup and a grace period. External PostgreSQL servers are never modified beyond explicitly requested schema/database creation and Mjolnir schema migrations. All retries must preserve idempotency/idempotency keys and never replay an operation whose commit state is ambiguous or whose external side effect may have completed. Keep backups of both database and non-database state when changing database format and document restore limits.

## Artifacts and Notes

Milestones 1 and 2 (2026-12-17): ten PostgreSQL tests pass, nine of them five times over and under the race detector, against PostgreSQL 16.16. Continue to record concise evidence here: migration/import command transcripts, `mj doctor`/`daemon status` outputs, managed-local no-listener verification (for example socket listing and directory permissions), concurrent migration/change-feed test output, upgrade/rollback transcripts, and final validation command summaries. Keep the plan self-contained and update the sections above as decisions change.

Upgrade from a SQLite release (2026-12-17): `python3 tests/e2e/sqlite_upgrade.py --old-mj OLD/mj --mj go/bin/mj --instance NAME`, with 0955842b3f as the old build, passes. A turn that runs during the upgrade ends normally, the conversation is whole, the first command of the new build takes 6.7 s on a busy computer, and the old build refuses the converted file. Also passing on PostgreSQL: the reliability scenarios `multi-client-happy-path`, `active-stop`, `uncertain-steer` and `live-checkpoints`; all crash hooks of `test_hook_chaos.py`; `create_survives_restart.py` in its three modes; `colocated_p2p.py`; and the `origin_delta_suspend.py` cases that pass on master.

## Interfaces and Dependencies

Go dependency: `github.com/jackc/pgx/v5` (pure Go; include `pgx/v5/stdlib`). No CGO requirement for `mj`/`mj-worker`. PostgreSQL server is an external/managed process, not linked into the Go binaries. Minimum supported external PostgreSQL major version should be chosen and enforced in one place; test at least the minimum and newest supported majors (planning target: PostgreSQL 16 through 18, with a single pinned major/minor for managed-local distribution). Required extension validation includes `pg_trgm` if retained for prompt search.

Configuration and setup interfaces (names may be finalized consistently during implementation but must be single-owned and documented):

- `core.DatabaseConfig` in `go/internal/core/config.go` (or adjacent file): connection DSN secret reference/fields, TLS options, schema/instance mapping; `Config.Database`. Resolution order: `MJ_DATABASE_URL` / `MJ_DATABASE_URL_FILE` (non-interactive/deployment) or explicit config/secret reference, with local managed mode supplying its own generated DSN to the daemon via a private config/secret or launcher environment. Never log raw values.
- `go/internal/store`: `PostgresConfig{URL, Schema, ...}`, `Database` handle (`OpenDatabase`, `Close`, `Migrate`, `CheckSchema`, leader/lock helpers), PostgreSQL migration files/runner, `mj_metadata`, `mj_schema_migrations`, `mj_change_outbox`, `mj_leases`, sequence allocator table, and an explicit database health/status query. Existing `Connection`/`Transaction`/`Queryer` wrappers remain available for store code and tests but are backed by PostgreSQL connections rather than SQLite files.
- `go/internal/store` legacy import boundary: an isolated SQLite-reader/importer package or subpackage (for example `go/internal/store/sqliteimport`) that owns the legacy reader/migration ladder needed for offline conversion, exposes import/verify options, and is never reachable from normal daemon store operations after cutover. CLI entry point documented and wired into setup/installer (`mj db migrate-from-sqlite` with explicit DSN/data-dir arguments and non-interactive mode).
- `go/internal/pglocal` (or equivalent dedicated package): `Ensure`, `Status`, `Start`, `Stop`, `Backup`, `Restore`/upgrade orchestration, pinned server manifest/binary locator, private socket/config generation, supervisor process, upgrade markers. It must not be imported by store query code; daemon interacts with it only through CLI/launcher/supervisor and the resulting DSN.
- Setup/CLI interfaces: `mj setup`/first-run setup database step, `mj doctor` database check, `mj daemon status` database/leader status, existing `go/internal/setup` setup-state machine integration, TUI/web/desktop setup and localized catalogs. Non-interactive daemon startup only consumes config/env/file DSN and fails with a structured localized error when absent/invalid.
- Release/CI interfaces: pinned PostgreSQL server artifacts/checksums/manifests per platform, install scripts placing/locating them, license/notice generation, and test/CI PostgreSQL services or managed-local integration provisioning.

Repository rules that remain in force: pure-Go cross-platform builds (`mj`/`mj-worker`), forward database upgrades for every shipped revision, never automatically downgrade a newer store, preserve worker/relay compatibility and worker durability, keep l10n catalogs complete, keep startup migrations lock-safe, use isolated `--instance`/temp data directories for tests, run tests outside the restricted sandbox, and commit/push only validated coherent changes without unrelated working-tree files.

Revision note (2026-12-17): recorded the finished foundation, what PostgreSQL's behaviour changed in the design of JSON access, search and cursors, and why the work stays off master until the cutover is whole.
