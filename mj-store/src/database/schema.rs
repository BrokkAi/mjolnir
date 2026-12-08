use super::*;
use rusqlite::OpenFlags;
use std::collections::HashMap;

const COMPATIBILITY_METADATA_VERSION: i64 = 30;

/// Expected compatibility floor shared by migration regressions. Compatible
/// migrations advance the revision without changing this contract.
#[cfg(test)]
pub(super) const MINIMUM_COMPATIBLE_VERSION: i64 = GITHUB_QUERY_REVISION;

fn migrate_orchestrator_policies(transaction: &Transaction<'_>) -> Result<()> {
    use mj_core::subagent::{SubagentPolicy, parse_stored_policy};

    for (select, update) in [
        (
            "SELECT session_id, subagents FROM sessions WHERE supervisors = 1 AND subagents IS NOT NULL",
            "UPDATE sessions SET subagents = ?2 WHERE session_id = ?1",
        ),
        (
            "SELECT p.profile_id, p.policy FROM subagent_preference p
             JOIN supervisor_preference s ON s.profile_id = p.profile_id WHERE s.enabled = 1",
            "UPDATE subagent_preference SET policy = ?2 WHERE profile_id = ?1",
        ),
    ] {
        let mut statement = transaction.prepare(select)?;
        let rows = statement
            .query_map([], |row| {
                Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        for (id, json) in rows {
            let mut policy = parse_stored_policy(&json)
                .with_context(|| format!("read sub-agent policy for {id}"))?;
            if let SubagentPolicy::Mjolnir { orchestrators, .. } = &mut policy {
                *orchestrators = true;
                transaction.execute(update, params![id, serde_json::to_string(&policy)?])?;
            }
        }
    }
    Ok(())
}

pub(super) struct SchemaState {
    pub(super) revision: i64,
    pub(super) minimum_compatible: Option<i64>,
}

impl SchemaState {
    pub(super) fn ensure_supported(&self) -> Result<()> {
        self.ensure_supported_by(SCHEMA_VERSION)
    }

    pub(super) fn ensure_supported_by(&self, supported: i64) -> Result<()> {
        let reason = if self.revision < supported {
            StoreSchemaMismatchReason::NeedsMigration
        } else if let Some(minimum_compatible) = self.minimum_compatible {
            if minimum_compatible <= supported {
                return Ok(());
            }
            StoreSchemaMismatchReason::Incompatible { minimum_compatible }
        } else {
            StoreSchemaMismatchReason::InvalidCompatibilityMetadata
        };
        Err(StoreSchemaMismatch {
            found: self.revision,
            supported,
            reason,
        }
        .into())
    }
}

/// The revision, ledger, and compatibility floor must describe one snapshot.
/// A missing floor is only legitimate before compatibility was introduced.
pub(super) fn read_schema_state(connection: &Connection) -> Result<SchemaState> {
    let snapshot = connection
        .unchecked_transaction()
        .context("start database compatibility snapshot")?;
    let revision: i64 = snapshot
        .query_row("PRAGMA user_version", [], |row| row.get(0))
        .context("read database migration revision")?;
    let minimum_compatible = if revision >= COMPATIBILITY_METADATA_VERSION {
        let invalid = || StoreSchemaMismatch {
            found: revision,
            supported: SCHEMA_VERSION,
            reason: StoreSchemaMismatchReason::InvalidCompatibilityMetadata,
        };
        let (count, singleton, floor, recorded): (i64, Option<i64>, Option<i64>, Option<i64>) =
            snapshot
                .query_row(
                    "SELECT count(*), min(singleton), min(minimum_compatible_version),
                    (SELECT max(version) FROM schema_migrations)
             FROM schema_compatibility",
                    [],
                    |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
                )
                .map_err(|error| {
                    // Missing tables/columns and invalid field types are
                    // structural. Busy, I/O, and interruption errors are not
                    // evidence of an incompatible migration.
                    let structural = match &error {
                        rusqlite::Error::SqliteFailure(code, _) => {
                            code.code == rusqlite::ErrorCode::Unknown
                        }
                        _ => true,
                    };
                    let error = anyhow::Error::new(error);
                    if structural {
                        error.context(invalid())
                    } else {
                        error.context("read database compatibility metadata")
                    }
                })?;
        if count != 1
            || singleton != Some(1)
            || recorded != Some(revision)
            || !floor
                .is_some_and(|floor| (COMPATIBILITY_METADATA_VERSION..=revision).contains(&floor))
        {
            return Err(invalid().into());
        }
        floor
    } else {
        None
    };
    snapshot
        .commit()
        .context("finish database compatibility snapshot")?;
    Ok(SchemaState {
        revision,
        minimum_compatible,
    })
}

/// The fence recorded in the store at `path`, read without creating,
/// migrating, or writing anything. A missing database is unfenced. This reads
/// the table directly, with no schema check, so any build can see a fence.
pub(super) fn read_store_fence_at(
    path: &Path,
) -> Result<Option<super::store_fence::StoreFenceRecord>> {
    if !path.exists() {
        return Ok(None);
    }
    let connection = Connection::open_with_flags(
        path,
        OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX,
    )
    .with_context(|| format!("open Mjolnir database read-only {}", path.display()))?;
    connection.busy_timeout(Duration::from_secs(5))?;
    connection.execute_batch("PRAGMA query_only = ON;")?;
    super::store_fence::read_store_fence(&connection)
}

pub fn database_path() -> PathBuf {
    mj_core::config::DataLayout::current().database()
}

/// Verify that this client can read the daemon's store without creating or
/// migrating it. Startup must pass this gate before handing out a connection,
/// even when an older daemon happens to speak the same wire protocol.
pub fn check_read_compatibility() -> Result<()> {
    open_reader_strict(&database_path()).map(drop)
}

/// A writer-capable connection whose transactions take the WAL write lock at
/// `BEGIN`, where the busy handler applies. A DEFERRED transaction that has
/// already read cannot wait: SQLite only calls the busy handler when the
/// connection holds no transaction, so the upgrade to a write returns
/// `SQLITE_BUSY` at once (issue 1117).
pub(super) fn open_writer(path: &Path) -> Result<Connection> {
    let mut connection = open_writable(path)?;
    connection.set_transaction_behavior(rusqlite::TransactionBehavior::Immediate);
    Ok(connection)
}

fn open_writable(path: &Path) -> Result<Connection> {
    open_writable_checking_fence(path, true)
}

/// [`open_writable`] for `mj daemon fence` and `unfence`, which write the
/// fence itself and so must open a fenced store. Migrates it like any writable
/// open.
pub(super) fn open_writable_ignoring_fence(path: &Path) -> Result<Connection> {
    open_writable_checking_fence(path, false)
}

fn open_writable_checking_fence(path: &Path, refuse_fenced: bool) -> Result<Connection> {
    // A writable open migrates the store, so this is where the decision
    // belongs: test binaries reach it without the controller lock.
    if let Some(store) = path.parent() {
        mj_core::config::ensure_may_control_store(store, "open this database for writing")?;
    }
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)
            .with_context(|| format!("create Mjolnir data directory {}", parent.display()))?;
    }
    let connection = Connection::open(path)
        .with_context(|| format!("open Mjolnir database {}", path.display()))?;
    connection.busy_timeout(Duration::from_secs(5))?;
    connection.execute_batch(
        "PRAGMA foreign_keys = ON;
         PRAGMA synchronous = FULL;",
    )?;
    // Before the schema is verified, because verifying migrates: a newer
    // build must refuse a fenced store without advancing it. A store without
    // the fence table is unfenced.
    if refuse_fenced && let Some(fence) = super::store_fence::read_store_fence(&connection)? {
        let data_dir = path.parent().unwrap_or(Path::new(""));
        return Err(fence.refusal(data_dir).into());
    }
    verify_schema_once(path, &connection)?;
    committed::observe_connection(&connection, path)?;
    Ok(connection)
}

pub(super) fn open(path: &Path) -> Result<Connection> {
    open_writer(path)
}

/// Open an existing database without permitting schema or data mutation.
/// Client processes use this path so an accidental write fails locally
/// instead of competing with the daemon's writer.
pub(super) fn open_reader(path: &Path) -> Result<Reader> {
    if cfg!(test) || mj_core::test_hooks::test_fixtures_enabled() {
        // Migration fixtures intentionally read older or uninitialized
        // schemas. The unpooled connection keeps SQLite's DEFERRED default.
        Ok(Reader {
            connection: Some(open_writable(path)?),
            home: None,
        })
    } else {
        open_reader_strict(path)
    }
}

/// Idle read-only connections kept per database file. Each new connection
/// parses the whole schema on its first query, which cost about 8 ms of CPU;
/// a daemon serving many readers spent most of its time doing that.
const IDLE_READERS_PER_STORE: usize = 8;

/// Which file a connection was opened on. A pooled connection is handed out
/// again only while the path still names that file, so a store that was
/// removed and created again under the same path is never read through a
/// connection to the old one. The idle connection keeps the old file open, so
/// a new file cannot be given its inode. Elsewhere than Unix, SQLite's own
/// sharing mode keeps an open store from being replaced, so the path alone
/// identifies it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct StoreIdentity {
    #[cfg(unix)]
    device: u64,
    #[cfg(unix)]
    inode: u64,
}

impl StoreIdentity {
    fn of(path: &Path) -> Option<Self> {
        let metadata = fs::metadata(path).ok()?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::MetadataExt as _;
            Some(Self {
                device: metadata.dev(),
                inode: metadata.ino(),
            })
        }
        #[cfg(not(unix))]
        {
            let _ = metadata;
            Some(Self {})
        }
    }
}

struct IdleReader {
    connection: Connection,
    identity: StoreIdentity,
}

/// The one owner of this process's read-only store connections.
fn idle_readers() -> &'static Mutex<HashMap<PathBuf, Vec<IdleReader>>> {
    static IDLE: OnceLock<Mutex<HashMap<PathBuf, Vec<IdleReader>>>> = OnceLock::new();
    IDLE.get_or_init(Mutex::default)
}

#[cfg(test)]
thread_local! {
    /// Read-only connections this thread opened rather than reused.
    static OPENED_READERS: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

/// A read-only store connection. Dropping it returns the connection to the
/// idle set for its store, unless it is still inside a transaction.
pub(super) struct Reader {
    connection: Option<Connection>,
    home: Option<(PathBuf, StoreIdentity)>,
}

impl std::fmt::Debug for Reader {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter
            .debug_struct("Reader")
            .field("home", &self.home)
            .finish_non_exhaustive()
    }
}

impl std::ops::Deref for Reader {
    type Target = Connection;

    fn deref(&self) -> &Connection {
        self.connection.as_ref().expect("reader connection is held")
    }
}

impl std::ops::DerefMut for Reader {
    fn deref_mut(&mut self) -> &mut Connection {
        self.connection.as_mut().expect("reader connection is held")
    }
}

impl Drop for Reader {
    fn drop(&mut self) {
        let (Some(connection), Some((path, identity))) = (self.connection.take(), self.home.take())
        else {
            return;
        };
        if !connection.is_autocommit() {
            return;
        }
        let mut idle = idle_readers()
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let readers = idle.entry(path).or_default();
        if readers.len() < IDLE_READERS_PER_STORE {
            readers.push(IdleReader {
                connection,
                identity,
            });
        }
    }
}

/// A read-only connection to `path`, reused when one is idle. Every checkout
/// checks the store's schema compatibility again, as a new connection did, so
/// a store that another build migrated is refused just the same. On a
/// connection that has already parsed the schema that check is a few small
/// queries; SQLite parses the schema again itself if it changed.
fn open_reader_strict(path: &Path) -> Result<Reader> {
    let identity = StoreIdentity::of(path);
    let reused = identity.and_then(|identity| {
        let mut idle = idle_readers()
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let readers = idle.get_mut(path)?;
        // A connection to a file the path no longer names is dropped here.
        readers.retain(|reader| reader.identity == identity);
        readers.pop().map(|reader| reader.connection)
    });
    let connection = match reused {
        Some(connection) => connection,
        None => {
            let connection = Connection::open_with_flags(
                path,
                OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX,
            )
            .with_context(|| format!("open Mjolnir database read-only {}", path.display()))?;
            #[cfg(test)]
            OPENED_READERS.with(|opened| opened.set(opened.get() + 1));
            connection.busy_timeout(Duration::from_secs(5))?;
            connection.execute_batch(
                "PRAGMA foreign_keys = ON;
                 PRAGMA query_only = ON;",
            )?;
            connection
        }
    };
    read_schema_state(&connection)?.ensure_supported()?;
    Ok(Reader {
        connection: Some(connection),
        home: identity.map(|identity| (path.to_owned(), identity)),
    })
}

/// Databases this process has already migrated. A controller owns its store
/// exclusively (`ControllerStoreGuard`), so a schema verified once stays
/// verified and later connections skip the migration probes entirely.
fn verified_schemas() -> &'static Mutex<HashSet<PathBuf>> {
    static VERIFIED: OnceLock<Mutex<HashSet<PathBuf>>> = OnceLock::new();
    VERIFIED.get_or_init(|| Mutex::new(HashSet::new()))
}

/// Stable cache identity for a database. The file itself may not exist yet, so
/// the canonicalized parent directory carries the identity.
fn schema_cache_key(path: &Path) -> PathBuf {
    let Some(parent) = path
        .parent()
        .filter(|parent| !parent.as_os_str().is_empty())
    else {
        return path.to_owned();
    };
    match (fs::canonicalize(parent), path.file_name()) {
        (Ok(canonical), Some(name)) => canonical.join(name),
        _ => path.to_owned(),
    }
}

/// Run the migration ladder the first time this process opens a database.
/// Later opens confirm compatibility without repeating schema repairs. A
/// database behind this build is migrated again, so a recreated file under a
/// reused path still converges. Compatible future stores are never repaired.
fn verify_schema_once(path: &Path, connection: &Connection) -> Result<()> {
    let key = schema_cache_key(path);
    let mut verified = verified_schemas()
        .lock()
        .unwrap_or_else(PoisonError::into_inner);
    // Converting a fresh file to WAL fails at once with SQLITE_BUSY, without
    // the busy handler, while another connection is migrating it. This lock
    // is what keeps first opens from overlapping, so the conversion belongs
    // under it. Once the file is WAL the pragma only reads the mode.
    connection.execute_batch("PRAGMA journal_mode = WAL;")?;
    let state = read_schema_state(connection)?;
    if state.revision > SCHEMA_VERSION
        || (state.revision == SCHEMA_VERSION && verified.contains(&key))
    {
        // An older build must never run its repairs against a newer schema.
        return state.ensure_supported();
    }
    // Holding the lock across the ladder keeps two first opens of the same
    // database from running the additive migration steps against each other.
    migrate_schema(connection, Some(&super::state_io::sessions_root_for(path)))?;
    read_schema_state(connection)?.ensure_supported()?;
    verified.insert(key);
    Ok(())
}

/// Forget that this process verified a database's schema. Only tests need it:
/// they simulate a store written by an older build by editing the schema of a
/// database this process has already opened, which no controller can do.
#[cfg(test)]
pub(super) fn forget_verified_schema(path: &Path) {
    verified_schemas()
        .lock()
        .unwrap_or_else(PoisonError::into_inner)
        .remove(&schema_cache_key(path));
}

/// Historical migration 144: stores written before it retain the complete
/// migration path, even when users skip many releases. New stores are created
/// at [`BASELINE_SCHEMA_VERSION`] and only run migrations above it.
fn migrate_origin_delta_archives(connection: &Connection) -> Result<()> {
    connection.execute_batch("BEGIN IMMEDIATE;
        UPDATE schema_compatibility SET minimum_compatible_version = 144 WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES (144, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
        PRAGMA user_version = 144;
        COMMIT;")?;
    Ok(())
}

/// A fresh store is created directly at this revision from `baseline.sql`.
/// Existing stores keep the complete forward migration path below it.
const BASELINE_SCHEMA_VERSION: i64 = 185;

/// The compatibility floor a fresh baseline store records. Revision 185 was a
/// breaking change, so a store created from this baseline rejects older builds.
const BASELINE_MINIMUM_COMPATIBLE_VERSION: i64 = 185;

/// The historical revision-33 baseline that stores written by Mjolnir 2.7.2
/// and older migrate through before the current ladder continues.
const LEGACY_BASELINE_SCHEMA_VERSION: i64 = 33;

/// The compatibility floor the historical baseline records. Migration 32
/// (ZCode) was the last breaking change before it.
#[cfg(test)]
const LEGACY_BASELINE_MINIMUM_COMPATIBLE_VERSION: i64 = 32;

// Data changes from the original accounting revision 67, also needed when
// upgrading the independently published project-catalog revision 67.
const ACCOUNTING_MIGRATION_SQL: &str = "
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
";

/// Temporary SQLite tuning active only while `migrate_schema` runs.
///
/// The daemon holds `ControllerStoreGuard` exclusively during startup
/// migrations, so we can raise SQLite's page cache, temp store, mmap ceiling,
/// index-sorter threads, and relax WAL per-step fsyncs for the migration
/// ladder, then restore every setting (and fsync WAL once) before returning.
struct MigrationTuningGuard<'a> {
    connection: &'a Connection,
    previous_cache_size: i64,
    previous_temp_store: i64,
    previous_mmap_size: Option<i64>,
    previous_threads: Option<i64>,
    previous_synchronous: i64,
    relaxed_synchronous: bool,
    restored: bool,
}

impl<'a> MigrationTuningGuard<'a> {
    /// 256 MiB page cache (allocated lazily by SQLite as pages are touched, so
    /// small stores keep minimal heap while multi-GB migrations avoid thrashing
    /// SQLite's 2 MiB default).
    const CACHE_SIZE_KIB: i64 = -262_144;
    /// 1 GiB mmap ceiling (SQLite clamps to file size; avoids read() syscalls
    /// during table scans and index builds).
    const MMAP_SIZE_BYTES: i64 = 1_073_741_824;
    /// Up to 4 SQLite sorter worker threads for `CREATE INDEX` (clamped by
    /// SQLite to `SQLITE_MAX_WORKER_THREADS`).
    const SORTER_THREADS: i64 = 4;

    fn enter(connection: &'a Connection) -> Result<Self> {
        let journal_mode: String =
            connection.pragma_query_value(None, "journal_mode", |row| row.get(0))?;
        let previous_cache_size: i64 =
            connection.pragma_query_value(None, "cache_size", |row| row.get(0))?;
        let previous_temp_store: i64 =
            connection.pragma_query_value(None, "temp_store", |row| row.get(0))?;
        // `:memory:` databases return no row for `PRAGMA mmap_size`, and builds
        // without worker-thread support may return no row for `PRAGMA threads`.
        let previous_mmap_size: Option<i64> = connection
            .pragma_query_value(None, "mmap_size", |row| row.get(0))
            .optional()?;
        let previous_threads: Option<i64> = connection
            .pragma_query_value(None, "threads", |row| row.get(0))
            .optional()?;
        let previous_synchronous: i64 =
            connection.pragma_query_value(None, "synchronous", |row| row.get(0))?;

        let relax_synchronous = journal_mode.eq_ignore_ascii_case("wal")
            && previous_synchronous >= 2
            && connection.is_autocommit();
        let mut guard = Self {
            connection,
            previous_cache_size,
            previous_temp_store,
            previous_mmap_size,
            previous_threads,
            previous_synchronous,
            relaxed_synchronous: false,
            restored: false,
        };
        let mut sql = format!("PRAGMA cache_size = {};", Self::CACHE_SIZE_KIB);
        if previous_mmap_size.is_some() {
            sql.push_str(&format!(" PRAGMA mmap_size = {};", Self::MMAP_SIZE_BYTES));
        }
        if previous_threads.is_some() {
            sql.push_str(&format!(" PRAGMA threads = {};", Self::SORTER_THREADS));
        }
        if connection.is_autocommit() {
            sql.push_str(" PRAGMA temp_store = MEMORY;");
        }
        if relax_synchronous {
            sql.push_str(" PRAGMA synchronous = NORMAL;");
        }
        connection.execute_batch(&sql)?;
        guard.relaxed_synchronous = relax_synchronous;
        Ok(guard)
    }

    fn restore_pragmas(&self) -> Result<()> {
        let mut sql = format!("PRAGMA cache_size = {};", self.previous_cache_size);
        if let Some(mmap_size) = self.previous_mmap_size {
            sql.push_str(&format!(" PRAGMA mmap_size = {mmap_size};"));
        }
        if let Some(threads) = self.previous_threads {
            sql.push_str(&format!(" PRAGMA threads = {threads};"));
        }
        if self.connection.is_autocommit() {
            sql.push_str(&format!(
                " PRAGMA temp_store = {};",
                self.previous_temp_store
            ));
            if self.relaxed_synchronous {
                sql.push_str(&format!(
                    " PRAGMA synchronous = {};",
                    self.previous_synchronous
                ));
            }
        }
        self.connection.execute_batch(&sql)?;
        Ok(())
    }

    fn finish(mut self) -> Result<()> {
        self.restored = true;
        self.restore_pragmas()?;
        if self.relaxed_synchronous && self.connection.is_autocommit() {
            // One tiny WAL commit under the restored synchronous=FULL flushes
            // every migration frame in `-wal` to disk without blocking startup
            // on a full WAL-to-main checkpoint copy.
            self.connection.execute_batch(
                "BEGIN IMMEDIATE;
                 UPDATE schema_compatibility
                     SET minimum_compatible_version = minimum_compatible_version
                     WHERE singleton = 1;
                 COMMIT;",
            )?;
        }
        Ok(())
    }
}

impl Drop for MigrationTuningGuard<'_> {
    fn drop(&mut self) {
        if !self.restored
            && let Err(error) = self.restore_pragmas()
        {
            tracing::warn!(%error, "could not restore SQLite PRAGMAs after failed migration");
        }
    }
}

/// Check foreign key integrity only for `rebuilt_tables` and tables that declare
/// a foreign key referencing one of them.
///
/// Unscoped `PRAGMA foreign_key_check` scans every table in the database,
/// including multi-GB tables such as `materialized_transcript_items` and
/// `api_events`, even when rebuilding a small unrelated table.
pub(super) fn has_foreign_key_violation_for_tables(
    connection: &Connection,
    rebuilt_tables: &[&str],
) -> Result<bool> {
    let tables: Vec<String> = connection
        .prepare(
            "SELECT name FROM sqlite_schema
             WHERE type = 'table' AND name NOT LIKE 'sqlite_%'",
        )?
        .query_map([], |row| row.get(0))?
        .collect::<rusqlite::Result<_>>()?;
    let mut fk_targets = connection.prepare("SELECT \"table\" FROM pragma_foreign_key_list(?1)")?;
    for table in tables {
        let is_rebuilt = rebuilt_tables
            .iter()
            .any(|target| target.eq_ignore_ascii_case(&table));
        let references_rebuilt = if is_rebuilt {
            true
        } else {
            let mut found = false;
            let mut rows = fk_targets.query([table.as_str()])?;
            while let Some(row) = rows.next()? {
                let target: String = row.get(0)?;
                if rebuilt_tables
                    .iter()
                    .any(|rebuilt| rebuilt.eq_ignore_ascii_case(&target))
                {
                    found = true;
                    break;
                }
            }
            found
        };
        if !references_rebuilt {
            continue;
        }
        let quoted = table.replace('"', "\"\"");
        if connection
            .prepare(&format!("PRAGMA foreign_key_check(\"{quoted}\")"))?
            .exists([])?
        {
            return Ok(true);
        }
    }
    Ok(false)
}

/// Single-pass streaming extractor for revision 153's transcript metadata.
///
/// Matches the original SQL (`json_valid` + `json_extract` for `$.kind`,
/// `$.streaming`, and `$.call.status`) while validating and parsing each row
/// once without allocating large payloads (`rawOutput`, `chunks`,
/// `terminal_outputs`).
fn extract_v153_transcript_metadata(body_json: &str) -> (String, bool) {
    use serde::de::{DeserializeSeed, Deserializer, IgnoredAny, MapAccess, SeqAccess, Visitor};

    enum RootKey {
        Kind,
        Streaming,
        Call,
        Other,
    }
    struct RootKeySeed;
    impl<'de> DeserializeSeed<'de> for RootKeySeed {
        type Value = RootKey;
        fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<RootKey, D::Error> {
            struct KeyVisitor;
            impl Visitor<'_> for KeyVisitor {
                type Value = RootKey;
                fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                    f.write_str("a JSON object key")
                }
                fn visit_str<E>(self, v: &str) -> Result<RootKey, E> {
                    Ok(match v {
                        "kind" => RootKey::Kind,
                        "streaming" => RootKey::Streaming,
                        "call" => RootKey::Call,
                        _ => RootKey::Other,
                    })
                }
            }
            deserializer.deserialize_str(KeyVisitor)
        }
    }

    enum CallKey {
        Status,
        Other,
    }
    struct CallKeySeed;
    impl<'de> DeserializeSeed<'de> for CallKeySeed {
        type Value = CallKey;
        fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<CallKey, D::Error> {
            struct KeyVisitor;
            impl Visitor<'_> for KeyVisitor {
                type Value = CallKey;
                fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                    f.write_str("a JSON object key")
                }
                fn visit_str<E>(self, v: &str) -> Result<CallKey, E> {
                    Ok(if v == "status" {
                        CallKey::Status
                    } else {
                        CallKey::Other
                    })
                }
            }
            deserializer.deserialize_str(KeyVisitor)
        }
    }

    struct SqliteNonZero;
    impl<'de> DeserializeSeed<'de> for SqliteNonZero {
        type Value = bool;
        fn deserialize<D: Deserializer<'de>>(self, deserializer: D) -> Result<bool, D::Error> {
            struct NonZeroVisitor;
            impl<'de> Visitor<'de> for NonZeroVisitor {
                type Value = bool;
                fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                    f.write_str("a JSON value")
                }
                fn visit_bool<E>(self, v: bool) -> Result<bool, E> {
                    Ok(v)
                }
                fn visit_i64<E>(self, v: i64) -> Result<bool, E> {
                    Ok(v != 0)
                }
                fn visit_u64<E>(self, v: u64) -> Result<bool, E> {
                    Ok(v != 0)
                }
                fn visit_f64<E>(self, v: f64) -> Result<bool, E> {
                    Ok(v != 0.0)
                }
                fn visit_unit<E>(self) -> Result<bool, E> {
                    Ok(false)
                }
                fn visit_str<E>(self, _: &str) -> Result<bool, E> {
                    Ok(true)
                }
                fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<bool, A::Error> {
                    while seq.next_element::<IgnoredAny>()?.is_some() {}
                    Ok(true)
                }
                fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<bool, A::Error> {
                    while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
                    Ok(true)
                }
            }
            deserializer.deserialize_any(NonZeroVisitor)
        }
    }

    enum OptionalStringField {
        Null,
        Text(String),
        Other,
    }
    struct OptionalStringSeed;
    impl<'de> DeserializeSeed<'de> for OptionalStringSeed {
        type Value = OptionalStringField;
        fn deserialize<D: Deserializer<'de>>(
            self,
            deserializer: D,
        ) -> Result<OptionalStringField, D::Error> {
            struct FieldVisitor;
            impl<'de> Visitor<'de> for FieldVisitor {
                type Value = OptionalStringField;
                fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                    f.write_str("a JSON value")
                }
                fn visit_unit<E>(self) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_str<E>(self, v: &str) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Text(v.to_owned()))
                }
                fn visit_string<E>(self, v: String) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Text(v))
                }
                fn visit_bool<E>(self, _: bool) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Other)
                }
                fn visit_i64<E>(self, _: i64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Other)
                }
                fn visit_u64<E>(self, _: u64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Other)
                }
                fn visit_f64<E>(self, _: f64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Other)
                }
                fn visit_seq<A: SeqAccess<'de>>(
                    self,
                    mut seq: A,
                ) -> Result<OptionalStringField, A::Error> {
                    while seq.next_element::<IgnoredAny>()?.is_some() {}
                    Ok(OptionalStringField::Other)
                }
                fn visit_map<A: MapAccess<'de>>(
                    self,
                    mut map: A,
                ) -> Result<OptionalStringField, A::Error> {
                    while map.next_entry::<IgnoredAny, IgnoredAny>()?.is_some() {}
                    Ok(OptionalStringField::Other)
                }
            }
            deserializer.deserialize_any(FieldVisitor)
        }
    }

    struct CallStatusSeed;
    impl<'de> DeserializeSeed<'de> for CallStatusSeed {
        type Value = OptionalStringField;
        fn deserialize<D: Deserializer<'de>>(
            self,
            deserializer: D,
        ) -> Result<OptionalStringField, D::Error> {
            struct CallVisitor;
            impl<'de> Visitor<'de> for CallVisitor {
                type Value = OptionalStringField;
                fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                    f.write_str("a JSON value")
                }
                fn visit_unit<E>(self) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_bool<E>(self, _: bool) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_i64<E>(self, _: i64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_u64<E>(self, _: u64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_f64<E>(self, _: f64) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_str<E>(self, _: &str) -> Result<OptionalStringField, E> {
                    Ok(OptionalStringField::Null)
                }
                fn visit_seq<A: SeqAccess<'de>>(
                    self,
                    mut seq: A,
                ) -> Result<OptionalStringField, A::Error> {
                    while seq.next_element::<IgnoredAny>()?.is_some() {}
                    Ok(OptionalStringField::Null)
                }
                fn visit_map<A: MapAccess<'de>>(
                    self,
                    mut map: A,
                ) -> Result<OptionalStringField, A::Error> {
                    let mut status: Option<OptionalStringField> = None;
                    while let Some(key) = map.next_key_seed(CallKeySeed)? {
                        if matches!(key, CallKey::Status) && status.is_none() {
                            status = Some(map.next_value_seed(OptionalStringSeed)?);
                        } else {
                            let _ = map.next_value::<IgnoredAny>()?;
                        }
                    }
                    Ok(status.unwrap_or(OptionalStringField::Null))
                }
            }
            deserializer.deserialize_any(CallVisitor)
        }
    }

    struct RootMeta {
        kind: String,
        streaming: bool,
        call_status: OptionalStringField,
    }
    impl Default for RootMeta {
        fn default() -> Self {
            Self {
                kind: String::new(),
                streaming: false,
                call_status: OptionalStringField::Null,
            }
        }
    }

    struct RootVisitor;
    impl<'de> Visitor<'de> for RootVisitor {
        type Value = RootMeta;
        fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.write_str("a JSON value")
        }
        fn visit_unit<E>(self) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_bool<E>(self, _: bool) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_i64<E>(self, _: i64) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_u64<E>(self, _: u64) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_f64<E>(self, _: f64) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_str<E>(self, _: &str) -> Result<RootMeta, E> {
            Ok(RootMeta::default())
        }
        fn visit_seq<A: SeqAccess<'de>>(self, mut seq: A) -> Result<RootMeta, A::Error> {
            while seq.next_element::<IgnoredAny>()?.is_some() {}
            Ok(RootMeta::default())
        }
        fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<RootMeta, A::Error> {
            let mut kind: Option<String> = None;
            let mut streaming: Option<bool> = None;
            let mut call_status: Option<OptionalStringField> = None;
            while let Some(key) = map.next_key_seed(RootKeySeed)? {
                match key {
                    RootKey::Kind if kind.is_none() => {
                        kind = Some(match map.next_value_seed(OptionalStringSeed)? {
                            OptionalStringField::Text(text) => text,
                            OptionalStringField::Null | OptionalStringField::Other => String::new(),
                        });
                    }
                    RootKey::Streaming if streaming.is_none() => {
                        streaming = Some(map.next_value_seed(SqliteNonZero)?);
                    }
                    RootKey::Call if call_status.is_none() => {
                        call_status = Some(map.next_value_seed(CallStatusSeed)?);
                    }
                    _ => {
                        let _ = map.next_value::<IgnoredAny>()?;
                    }
                }
            }
            Ok(RootMeta {
                kind: kind.unwrap_or_default(),
                streaming: streaming.unwrap_or(false),
                call_status: call_status.unwrap_or(OptionalStringField::Null),
            })
        }
    }

    let mut deserializer = serde_json::Deserializer::from_str(body_json);
    let Ok(meta) = deserializer.deserialize_any(RootVisitor) else {
        return (String::new(), true);
    };
    if deserializer.end().is_err() {
        return (String::new(), true);
    }
    let settled = match meta.kind.as_str() {
        "agent" | "thought" => !meta.streaming,
        "tool" => match &meta.call_status {
            OptionalStringField::Null => false,
            OptionalStringField::Text(status) => {
                !matches!(status.as_str(), "pending" | "in_progress")
            }
            OptionalStringField::Other => true,
        },
        _ => true,
    };
    (meta.kind, settled)
}

/// Revision 153: add spilled-detail pointers and indexed transcript metadata.
///
/// Extracts `item_kind` and `settled` in a single zero-copy Rust pass per row
/// instead of running SQLite's `json_valid`/`json_extract` 5–6 times per row
/// over multi-MB tool payloads.
fn migrate_transcript_metadata_v153(connection: &Connection) -> Result<()> {
    const BATCH_ROWS: i64 = 512;
    let started = std::time::Instant::now();
    let transaction =
        Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
    transaction.execute_batch(
        "ALTER TABLE materialized_transcript_items ADD COLUMN detail_offset INTEGER;
         ALTER TABLE materialized_transcript_items ADD COLUMN detail_len INTEGER;
         ALTER TABLE materialized_transcript_items ADD COLUMN item_kind TEXT NOT NULL DEFAULT '';
         ALTER TABLE materialized_transcript_items ADD COLUMN settled INTEGER NOT NULL DEFAULT 1;
         ALTER TABLE materialized_transcript_items ADD COLUMN update_ordinal INTEGER NOT NULL DEFAULT 0;",
    )?;
    let mut updated_rows: u64 = 0;
    {
        let mut select = transaction.prepare(
            "SELECT rowid, COALESCE(latest_content_event_ordinal, position), body_json
             FROM materialized_transcript_items
             WHERE rowid > ?1
             ORDER BY rowid
             LIMIT ?2",
        )?;
        let mut update = transaction.prepare(
            "UPDATE materialized_transcript_items
             SET item_kind = ?1, settled = ?2, update_ordinal = ?3
             WHERE rowid = ?4",
        )?;
        let mut last_rowid: i64 = 0;
        let mut batch: Vec<(i64, i64, String, bool)> = Vec::with_capacity(BATCH_ROWS as usize);
        loop {
            batch.clear();
            let mut rows = select.query(params![last_rowid, BATCH_ROWS])?;
            while let Some(row) = rows.next()? {
                let rowid: i64 = row.get(0)?;
                let update_ordinal: i64 = row.get(1)?;
                let body_json = row.get_ref(2)?.as_str()?;
                let (item_kind, settled) = extract_v153_transcript_metadata(body_json);
                batch.push((rowid, update_ordinal, item_kind, settled));
                last_rowid = rowid;
            }
            drop(rows);
            if batch.is_empty() {
                break;
            }
            for &(rowid, update_ordinal, ref item_kind, settled) in &batch {
                update.execute(params![item_kind, settled, update_ordinal, rowid])?;
            }
            updated_rows += batch.len() as u64;
        }
    }
    transaction.execute_batch(
        "CREATE INDEX materialized_transcript_update_ordinal
             ON materialized_transcript_items (session_id, update_ordinal, position, stable_id);
         CREATE INDEX materialized_transcript_unsettled
             ON materialized_transcript_items (session_id, position, stable_id) WHERE settled = 0;
         UPDATE schema_compatibility
             SET minimum_compatible_version = 153 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at)
             VALUES (153, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version=153;",
    )?;
    transaction.commit()?;
    if updated_rows > 0 {
        tracing::info!(
            rows = updated_rows,
            elapsed_ms = started.elapsed().as_millis() as u64,
            "backfilled transcript metadata for schema 153"
        );
    }
    Ok(())
}

/// `sessions_root` is the managed archive directory derived from the path the
/// store was opened with; `None` for databases with no data directory.
pub(super) fn migrate_schema(connection: &Connection, sessions_root: Option<&Path>) -> Result<()> {
    let state = read_schema_state(connection)?;
    let mut version = state.revision;
    if version > SCHEMA_VERSION {
        return state.ensure_supported();
    }
    let started = std::time::Instant::now();
    let tuning = if version < SCHEMA_VERSION {
        Some(MigrationTuningGuard::enter(connection)?)
    } else {
        None
    };
    if version == 0 {
        // A fresh store is already at every revision its baseline contains;
        // only migrations newer than the baseline apply to it.
        version = create_baseline_schema(connection)?;
    } else if version < LEGACY_BASELINE_SCHEMA_VERSION {
        super::legacy_schema::migrate_to_baseline(connection)
            .context("upgrade historical database schema")?;
        version = LEGACY_BASELINE_SCHEMA_VERSION;
    }
    // Compatible: adds one table. Older readers ignore it and treat read-write
    // mounts as copy-on-write, a behaviour difference rather than lost data.
    // Older writers rewrite `session_mounts` but never touch this table, so its
    // rows survive their updates; a row only applies while a mount with the same
    // source and destination is still not read-only, so an older build that
    // makes the mount read-only or removes it keeps that choice. The
    // compatibility floor stays where it is.
    if version < 34 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Compatible: adds one nullable column. Older readers ignore it, and the
    // older writer's session upsert lists columns explicitly, so it preserves
    // the value. An older executable launching such a session uses the shared
    // `/workspace` instead of the recorded per-session path, which is a
    // behaviour difference, not data loss. The compatibility floor stays where
    // it is.
    if version < 35 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN container_workspace TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (35, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 35;
             COMMIT;",
        )?;
    }
    // Compatible: adds one nullable column. Older readers ignore it, and the
    // older writer's session upsert lists columns explicitly, so it preserves
    // the value. An older executable launching such a session runs it without
    // the mbx build cache, which is a behaviour difference, not data loss. The
    // compatibility floor stays where it is.
    if version < 36 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN build_cache_json TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (36, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 36;
             COMMIT;",
        )?;
    }
    // Compatible: adds one nullable column to `session_targets`. Only a
    // container sub-agent child row ever carries a value, and older builds
    // could never start such a child, so an older update that rewrites the row
    // without the column loses nothing usable. Older readers ignore it. The
    // compatibility floor stays where it is.
    if version < 37 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE session_targets ADD COLUMN borrowed_from TEXT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (37, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 37;
             COMMIT;",
        )?;
    }
    // Compatible: adds one table holding the dashboard's conversation pane
    // arrangement per workspace. Older readers never select from it and older
    // writers never touch it, so their updates leave its rows intact; a
    // workspace deleted by an older build still removes them through the
    // foreign key. Losing the table only means the conversation area opens as
    // a single pane. The compatibility floor stays where it is.
    if version < 38 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS workspace_layouts (
                 workspace_id TEXT PRIMARY KEY REFERENCES workspaces(workspace_id) ON DELETE CASCADE,
                 layout TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (38, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 38;
             COMMIT;",
        )?;
    }
    // Breaking: persisted input_required API events can now omit the structured
    // request. Older readers require it and fail to deserialize the event log;
    // the shared read/write compatibility floor must advance with the revision.
    if version < 39 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 39 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (39, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 39;
             COMMIT;",
        )?;
    }
    // Breaking: native child projections and relay observations must be preserved
    // by every reader/writer; older builds cannot interpret their lifecycle.
    if version < 40 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Breaking: clear-context relay commands/outcomes are persisted in event
    // JSON. Older readers cannot decode them or honor the context boundary.
    if version < 41 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 41 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (41, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 41;
             COMMIT;",
        )?;
    }

    // Breaking: older layout writers discard Browse identity and pin badges.
    if version < 42 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 42 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (42, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 42;
             COMMIT;",
        )?;
    }

    // Breaking: durable steering commands/observations and native availability
    // cannot be interpreted or preserved by older readers and writers.
    if version < 43 {
        connection.execute_batch("BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = 43 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (43, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 43;
            COMMIT;")?;
    }

    // Breaking: new quota recovery commands in stored relay JSON cannot be
    // read or preserved by older binaries, even though the cache is additive.
    if version < 44 {
        connection.execute_batch("BEGIN IMMEDIATE;
            CREATE TABLE quota_reset_cache (identity TEXT PRIMARY KEY, body TEXT NOT NULL);
            UPDATE schema_compatibility SET minimum_compatible_version = 44 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (44, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 44;
            COMMIT;")?;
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
        let add_column =
            match super::legacy_schema::table_has_column(connection, "sessions", "launch_base")? {
                true => "",
                false => "ALTER TABLE sessions ADD COLUMN launch_base TEXT;",
            };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (45, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 45;
             COMMIT;"
        ))?;
    }

    // Breaking: older writers can replace a target without updating its saved
    // connection, leaving access metadata attached to the wrong resource.
    // Refuse both older readers and writers before they operate that target.
    if version < 46 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "target_runtime_json",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN target_runtime_json TEXT;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE schema_compatibility SET minimum_compatible_version = 46 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (46, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 46;
             COMMIT;"
        ))?;
    }

    // Breaking: the managed checkout JSON can now describe an independent
    // clone. Older readers reject its `kind`, and older writers cannot safely
    // retain that clone's unpublished commits during lifecycle cleanup.
    if version < 47 {
        let add_branch =
            if super::legacy_schema::table_has_column(connection, "sessions", "launch_branch")? {
                ""
            } else {
                "ALTER TABLE sessions ADD COLUMN launch_branch TEXT;"
            };
        let add_publication = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "publication_json",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN publication_json TEXT;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_branch}
             {add_publication}
             UPDATE schema_compatibility SET minimum_compatible_version = 47 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (47, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 47;
             COMMIT;",
        ))?;
    }

    // Breaking: stored relay JSON can now hold the steering-returned outcome,
    // and stored active-turn JSON the prompt a steer continued, which older
    // readers reject and older writers would drop.
    if version < 48 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 48 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (48, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 48;
             COMMIT;",
        )?;
    }

    // Breaking: a sub-agent record can now say its child has the `handback`
    // tool, and older readers refuse the unknown field. The reports themselves
    // live in their own table, because a full state save rewrites every
    // sub-agent record from whatever copy the saving controller holds.
    if version < 49 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Compatible: a new nullable column that only this build reads. Older
    // readers ignore it, and older writers name their columns, so an update
    // from one keeps it.
    if version < 50 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "subagent_handbacks",
            "awaited_ordinal",
        )? {
            ""
        } else {
            "ALTER TABLE subagent_handbacks ADD COLUMN awaited_ordinal INTEGER;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (50, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 50;
             COMMIT;"
        ))?;
    }

    // Compatible: the directory on the parent's target where a child writes
    // the details its report points to. A nullable column only this build
    // reads, like `awaited_ordinal`.
    if version < 51 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "subagent_handbacks",
            "report_dir",
        )? {
            ""
        } else {
            "ALTER TABLE subagent_handbacks ADD COLUMN report_dir TEXT;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (51, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 51;
             COMMIT;"
        ))?;
    }

    // Compatible: adds one table that only this build reads. It lists the
    // sub-agents a parent's suspend stopped until the parent's model has been
    // told. It is not a column of `sessions` because a full state save
    // rewrites every session row from whatever copy the saving controller
    // holds, which could drop the list or bring back one already delivered.
    // Rows go with their parent's session row.
    if version < 52 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: a sub-agent whose turn ended can be stored as `parked`. The
    // `sessions.state` constraint has to be rebuilt to admit it, and an older
    // reader panics on a state it does not know, so the floor rises with the
    // revision.
    if version < 53 {
        migrate_parked_session_state(connection)?;
    }

    // Breaking: older daemons cannot enforce exact checkout preparation on
    // admitted sessions, so they must not recover or provision these records.
    if version < 54 {
        let add_column =
            if super::legacy_schema::table_has_column(connection, "sessions", "checkout_json")? {
                ""
            } else {
                "ALTER TABLE sessions ADD COLUMN checkout_json TEXT;"
            };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE schema_compatibility SET minimum_compatible_version = 54 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (54, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 54;
             COMMIT;"
        ))?;
    }

    // Breaking: older daemons cannot enforce the runtime constraint or read
    // the new runtime receipt stored in relay/API events.
    if version < 55 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "expected_runtime_identity",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN expected_runtime_identity TEXT;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE schema_compatibility SET minimum_compatible_version = 55 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (55, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 55;
             COMMIT;"
        ))?;
    }

    // Breaking: older readers/writers cannot honor None or fixed model/effort.
    if version < 56 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "subagents",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN subagents TEXT CHECK(subagents IS NULL OR json_valid(subagents));"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE sessions SET subagents = CASE WHEN mjolnir_subagents = 1
                 THEN '{{\"mode\":\"all_models\"}}' ELSE '{{\"mode\":\"native\"}}' END WHERE subagents IS NULL AND mjolnir_subagents IS NOT NULL;
             CREATE TABLE IF NOT EXISTS subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
             UPDATE schema_compatibility SET minimum_compatible_version = 56 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES (56, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 56;
             COMMIT;"
        ))?;
    }

    // Breaking: typed event bodies cannot be decoded by older readers, and
    // pending checkpoint identities must survive every writer's transitions.
    if version < 57 {
        let tx = connection.unchecked_transaction()?;
        tx.execute_batch("DROP TRIGGER IF EXISTS api_session_error_updated;
            DROP TRIGGER IF EXISTS api_session_error_inserted;
            CREATE TABLE IF NOT EXISTS checkpoint_operations (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                command_id TEXT NOT NULL UNIQUE,
                related_command_ids TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(related_command_ids))
            ) STRICT;")?;
        super::events::migrate_event_outcomes(&tx)?;
        tx.execute_batch("UPDATE schema_compatibility SET minimum_compatible_version = 57 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (57, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 57;")?;
        tx.commit()?;
    }

    // Breaking: relay assessment observations and seeded-context commands are
    // persisted as JSON that older readers cannot decode or preserve.
    if version < 58 {
        connection.execute_batch("BEGIN IMMEDIATE;
            UPDATE schema_compatibility SET minimum_compatible_version = 58 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (58, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 58;
            COMMIT;")?;
    }

    // Breaking: an older daemon cannot resume acknowledged startup delivery
    // and may instead restore or resend its prompt with a different identity.
    if version < 59 {
        connection.execute_batch("BEGIN IMMEDIATE;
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
            COMMIT;")?;
    }
    // Breaking: older dispatchers would resolve a prepared request's target
    // again instead of honoring its persisted effect identity and outcome.
    if version < 60 {
        connection.execute_batch("BEGIN IMMEDIATE;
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
            COMMIT;")?;
    }
    // Breaking: older review hosts clear active reviews on startup and cannot
    // reconstruct or preserve the durable orchestration and effect outbox.
    if version < 61 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "turn_review_state",
            "orchestration",
        )? {
            ""
        } else {
            "ALTER TABLE turn_review_state ADD COLUMN orchestration TEXT;"
        };
        connection.execute_batch(&format!("BEGIN IMMEDIATE;
            {add_column}
            UPDATE schema_compatibility SET minimum_compatible_version = 61 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (61, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 61;
            COMMIT;"))?;
    }
    // Breaking: older recovery cannot distinguish an accepted worker swap
    // awaiting readiness from a worker that should be recreated or abandoned.
    if version < 62 {
        connection.execute_batch("BEGIN IMMEDIATE;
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
            COMMIT;")?;
    }

    // Breaking: older delegation executors do not fence delayed lifecycle
    // effects against the durable incarnation they originally selected.
    if version < 63 {
        connection.execute_batch("BEGIN IMMEDIATE;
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
            COMMIT;")?;
    }

    // Breaking: Move-only handoffs do not contain workspace backups. Older
    // daemons can mistake a retained source for a target safe to destroy.
    if version < 64 {
        connection.execute_batch("BEGIN IMMEDIATE;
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
            COMMIT;")?;
    }

    // Breaking: removes the durable review orchestration and the execution
    // incarnation fence that migrations 61 and 63 introduced. Reviews running
    // when the daemon stops are cancelled and re-covered by the next review,
    // and a sub-agent close is admitted once per request instead of being
    // fenced against a resumed child. An older daemon would still write both.
    if version < 65 {
        let drop_column = if super::legacy_schema::table_has_column(
            connection,
            "turn_review_state",
            "orchestration",
        )? {
            "ALTER TABLE turn_review_state DROP COLUMN orchestration;"
        } else {
            ""
        };
        connection.execute_batch(&format!("BEGIN IMMEDIATE;
            DROP TRIGGER IF EXISTS session_incarnation_insert;
            DROP TRIGGER IF EXISTS session_incarnation_resume;
            DROP TABLE IF EXISTS session_incarnations;
            {drop_column}
            UPDATE schema_compatibility SET minimum_compatible_version = 65 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (65, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 65;
            COMMIT;"))?;
    }

    // Breaking: removes the saved runtime constraint; older daemons still
    // read and write it. Historical receipts remain readable in event history.
    if version < 66 {
        let drop_column = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "expected_runtime_identity",
        )? {
            "ALTER TABLE sessions DROP COLUMN expected_runtime_identity;"
        } else {
            ""
        };
        connection.execute_batch(&format!("BEGIN IMMEDIATE;
            {drop_column}
            UPDATE schema_compatibility SET minimum_compatible_version = 66 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (66, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 66;
            COMMIT;"))?;
    }

    // Breaking: accounting is owned by durable session identities. Older
    // projection writers cannot capture selections or preserve tree identity.
    if version < 67 {
        connection.execute_batch(&format!("BEGIN IMMEDIATE;
            {ACCOUNTING_MIGRATION_SQL}
            UPDATE schema_compatibility SET minimum_compatible_version = 67 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (67, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version = 67;
            COMMIT;"))?;
    }

    // Breaking: older daemons cannot decode or resume startup teardown, and
    // would release capacity or provision over a surviving failed worker.
    if version < 68 {
        migrate_startup_cleanup_state(connection)?;
    }

    // Breaking: revision 67 existed in two branches (accounting or projects).
    // Reconcile both histories; neither older writer can preserve the union.
    if version < 69 {
        let has_accounting = connection
            .prepare(
                "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='subagent_accounting'",
            )?
            .exists([])?;
        let accounting = if has_accounting {
            ""
        } else {
            ACCOUNTING_MIGRATION_SQL
        };
        let add_snapshot = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "project_json",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN project_json TEXT CHECK(project_json IS NULL OR json_valid(project_json));"
        };
        connection.execute_batch(&format!("BEGIN IMMEDIATE;
            {accounting}
            {add_snapshot}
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
            COMMIT;"))?;
    }

    // Compatible: only shortens existing title text. Older readers and writers
    // accept the same column and values; no schema or JSON shape changes.
    if version < 70 {
        let transaction = connection.unchecked_transaction()?;
        let titles: Vec<(String, String)> = transaction
            .prepare("SELECT session_id, acp_session_title FROM sessions WHERE length(acp_session_title) > ?1")?
            .query_map([mj_core::state::MAX_SESSION_TITLE_CHARS], |row| {
                Ok((row.get(0)?, row.get(1)?))
            })?
            .collect::<rusqlite::Result<_>>()?;
        for (session_id, title) in titles {
            transaction.execute(
                "UPDATE sessions SET acp_session_title = ?2 WHERE session_id = ?1",
                params![session_id, mj_core::state::normalize_session_title(&title)],
            )?;
        }
        transaction.execute_batch(
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (70, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 70;",
        )?;
        transaction.commit()?;
    }

    // Breaking: older strict Move JSON readers discard prepared EC2 ownership.
    if version < 71 {
        let transaction = connection.unchecked_transaction()?;
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version=71 WHERE singleton=1;
             INSERT INTO schema_migrations(version,applied_at)
                 VALUES(71,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version=71;",
        )?;
        transaction.commit()?;
    }

    // Compatible: adds one nullable column. Older readers ignore it, and the
    // older writer's session upsert lists columns explicitly, so it preserves
    // the value. An older executable reviews such a session by `[review]`
    // alone, which is a behaviour difference, not data loss. The
    // compatibility floor stays where it is.
    if version < 72 {
        let add_column =
            if super::legacy_schema::table_has_column(connection, "sessions", "review_json")? {
                ""
            } else {
                "ALTER TABLE sessions ADD COLUMN review_json TEXT;"
            };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (72, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 72;
             COMMIT;"
        ))?;
    }

    // Compatible: adds a table for accepted session restarts. Older builds do
    // not query or rewrite it, and session updates leave its rows intact. A
    // restart row is removed only by the newer daemon after completion or an
    // explicit cancellation, so the compatibility floor stays where it is.
    if version < 73 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: older daemons do not know the `opencode` harness. They skip
    // such a session when loading state, and the next full state save deletes
    // it, so the compatibility floor rises with the new harness kind.
    if version < 74 {
        migrate_opencode_harness_kind(connection)?;
    }

    // Compatible: adds only mailbox/GitHub tables. Older daemons do not read
    // or rewrite them, and these tables deliberately have no session foreign
    // keys so older session-table maintenance cannot cascade away queued data.
    // The current daemon prunes rows after it observes a destroyed session.
    if version < 75 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Compatible: adds a nullable mailbox failure column. Protocol-75 readers
    // ignore it, and the accepted_at marker keeps them from retrying a row
    // already failed by a newer daemon; their explicit-column updates preserve
    // the failure value. The compatibility floor stays at 74.
    if version < 76 {
        let add_column =
            if super::legacy_schema::table_has_column(connection, "mailbox_outbox", "failure")? {
                ""
            } else {
                "ALTER TABLE mailbox_outbox ADD COLUMN failure TEXT;"
            };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (76, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 76;
             COMMIT;"
        ))?;
    }

    // Compatible: abandoned composer prompts have no relay event ordinal.
    // Older readers select the history id, session, and text without decoding
    // this column; older writers continue inserting non-null ordinals. The
    // uniqueness constraint and existing rows are preserved, and NULL ordinals
    // remain distinct under SQLite's UNIQUE semantics.
    if version < 77 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: older readers cannot decode the typed `message` transcript
    // body. Preserve all history and advance both read/write compatibility.
    if version < 78 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 78 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (78, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 78;
             COMMIT;",
        )?;
    }

    // Breaking: runtime JSON now records native cache placement. Older writers
    // discard that field, losing the authoritative path of fixed container
    // mounts during lifecycle transitions. No existing placement is changed.
    if version < 79 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 79 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (79, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 79;
             COMMIT;",
        )?;
    }

    // Compatible: adds two columns with defaults, the per-session opt-outs
    // from project memory and from the agent mailbox. Older readers ignore
    // them, and the older writer's session upsert lists columns explicitly, so
    // it preserves the values. An older executable would start such a session
    // with the workspace's project memory and the mailbox, which is a
    // behaviour difference after a manual downgrade, not data loss. The
    // compatibility floor stays where it is.
    if version < 80 {
        let add_column = |column: &str| -> Result<String> {
            Ok(
                if super::legacy_schema::table_has_column(connection, "sessions", column)? {
                    String::new()
                } else {
                    format!("ALTER TABLE sessions ADD COLUMN {column} INTEGER NOT NULL DEFAULT 0;")
                },
            )
        };
        let add_columns = add_column("no_project_memory")? + &add_column("no_mailbox")?;
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_columns}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (80, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 80;
             COMMIT;"
        ))?;
    }

    // Breaking: older readers cannot decode the new mjolnir policy or task_type
    // spawn actions; older writers can discard those durable routing choices.
    if version < 81 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 81 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (81, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 81;
             COMMIT;",
        )?;
    }

    // Breaking: older readers reject semantic turn kinds, and older writers
    // discard the exact raw outcome retained beside the semantic projection.
    if version < 82 {
        migrate_turn_outcome_schema(connection)?;
    }

    // Breaking: older daemons reject the recreation phase and discard applied
    // container settings from target_runtime_json when saving a session.
    if version < 83 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Keep notification_epoch for schema-84 compatibility; new notifications do not use it.
    // Breaking: older daemons cannot decode persisted AwaitChildren requests
    // and discard the worker-owned child-wait intent from continuation state.
    if version < 84 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE subagent_sessions ADD COLUMN notification_epoch INTEGER NOT NULL DEFAULT 0 CHECK(notification_epoch >= 0);
             UPDATE schema_compatibility SET minimum_compatible_version = 84 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (84, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 84;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons address the removed feed and PR-state columns.
    // Reset progress atomically so existing watches deliver only new activity.
    if version < 85 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Compatible: older readers and writers leave this independent receipt
    // table intact; no existing JSON, enum, or update contract changes.
    if version < 86 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: stored elicitation requests can say they are tool permission
    // forms (`tool_permission`), and older readers refuse the unknown field.
    if version < 87 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 87 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (87, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 87;
             COMMIT;",
        )?;
    }

    // Breaking: a container's applied settings in target_runtime_json now
    // record the default image it was created from, which decides whether an
    // upgrade recreates it. Older writers discard that field, and the
    // container would then never move to the upgraded image's worker.
    if version < 88 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 88 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (88, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 88;
             COMMIT;",
        )?;
    }

    // Breaking: a Restart intent can now be automatic, the container
    // recreation an upgrade starts on its own. Such a Restart defers rather
    // than interrupting work; an older daemon would recover it as one a person
    // asked for and interrupt a running turn to finish it.
    if version < 89 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE session_restart_intents ADD COLUMN automatic INTEGER NOT NULL DEFAULT 0 CHECK(automatic IN (0, 1));
             UPDATE schema_compatibility SET minimum_compatible_version = 89 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (89, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 89;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons do not know the `mimo` harness. They skip such
    // sessions when loading state, and a full state save would delete them, so
    // the compatibility floor rises with the new harness kind. MiMo Code has
    // since been removed; the constraint keeps admitting `mimo` so rows an
    // earlier release wrote stay readable, and loading skips them.
    if version < 90 {
        migrate_mimo_harness_kind(connection)?;
    }

    // Breaking: older daemons interpret every restart as checkpoint-based
    // recreation and can delete storage retained by an explicit upgrade.
    if version < 91 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE session_restart_intents ADD COLUMN container_upgrade_json TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 91 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (91, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 91;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons do not know the `dsh` harness. They skip such
    // sessions when loading state, and a full state save would delete them, so
    // the compatibility floor rises with the new harness kind.
    if version < 92 {
        admit_harness_kind(connection, "mimo", "dsh", 92)
            .context("migrate DSH harness constraints")?;
    }

    // Compatible: each turn's selection now records the profile that ran it,
    // so usage reports can filter by profile across sub-agent trees and after
    // a child is destroyed. Older daemons name their columns when recording a
    // selection and never read this one; turns they record leave it NULL,
    // which the report treats as an unknown profile. Existing rows take their
    // session's current profile, the only record that survives for them.
    if version < 93 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE session_turn_selections ADD COLUMN profile TEXT;
             UPDATE session_turn_selections SET profile = (
                 SELECT last_profile FROM sessions s
                 WHERE s.session_id = session_turn_selections.session_id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (93, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 93;
             COMMIT;",
        )?;
    }

    // Compatible: the new frontier is projection bookkeeping. Older readers
    // ignore it and older named-column upserts preserve it; the read/write
    // floor stays at 92. Rebuilds must not publish old questions as new mail.
    if version < 94 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "materialized_sessions",
            "input_required_event_frontier",
        )? {
            ""
        } else {
            "ALTER TABLE materialized_sessions ADD COLUMN input_required_event_frontier INTEGER NOT NULL DEFAULT 0 CHECK(input_required_event_frontier >= 0);"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE materialized_sessions SET input_required_event_frontier = max(input_required_event_frontier, applied_event_ordinal);
             INSERT INTO schema_migrations(version, applied_at) VALUES (94, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 94;
             COMMIT;"
        ))?;
    }

    // Breaking: older daemons still read and write the removed plan-review tables.
    if version < 95 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             DROP TABLE IF EXISTS second_opinion_reviews;
             DROP TABLE IF EXISTS second_opinion_defaults;
             UPDATE schema_compatibility SET minimum_compatible_version = 95 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (95, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 95;
             COMMIT;",
        )?;
    }

    // Breaking: older readers reject reviewer child records, and must never
    // deliver a reviewer's private verdict as an ordinary child report.
    if version < 96 {
        let child_state = if super::legacy_schema::table_has_column(
            connection,
            "turn_review_state",
            "child_session_id",
        )? {
            ""
        } else {
            "ALTER TABLE turn_review_state ADD COLUMN child_session_id TEXT;
             UPDATE subagent_sessions SET request_key = 'worker:' || request_key;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {child_state}
             UPDATE schema_compatibility SET minimum_compatible_version = 96 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (96, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 96;
             COMMIT;",
        ))?;
    }

    // Breaking: older daemons cannot decode durable RequestReview delegation
    // actions or ReviewVerdict mailbox bodies. Refuse their reads and writes
    // before either new enum value can be stored.
    if version < 97 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 97 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (97, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 97;
             COMMIT;",
        )?;
    }

    // Breaking: a session on a remote Apple container host records the new
    // `ssh-apple-container` target kind, and older readers treat an unknown
    // kind as impossible. Refuse their reads and writes before such a row can
    // be stored. The table is recreated because SQLite cannot widen a column
    // CHECK in place.
    if version < 98 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot decode OperatorAway/OperatorBack mailbox bodies.
    if version < 99 {
        let add_frontier = if legacy_schema::table_has_column(
            connection,
            "materialized_sessions",
            "operator_away_event_frontier",
        )? {
            ""
        } else {
            "ALTER TABLE materialized_sessions ADD COLUMN operator_away_event_frontier INTEGER NOT NULL DEFAULT 0 CHECK(operator_away_event_frontier >= 0);"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS operator_away (singleton INTEGER PRIMARY KEY CHECK(singleton=1), away INTEGER NOT NULL CHECK(away IN (0,1)), revision INTEGER NOT NULL DEFAULT 0 CHECK(revision >= 0));
             INSERT OR IGNORE INTO operator_away(singleton,away,revision) VALUES(1,0,0);
             CREATE TABLE IF NOT EXISTS operator_away_workers (session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE, protocol INTEGER NOT NULL);
             CREATE TABLE IF NOT EXISTS operator_away_requests (session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE, requested_seq INTEGER NOT NULL, elicitation_id TEXT NOT NULL, request TEXT NOT NULL, period INTEGER NOT NULL, resolved_seq INTEGER, action TEXT, PRIMARY KEY(session_id, requested_seq));
             {add_frontier}
             UPDATE schema_compatibility SET minimum_compatible_version = 99 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(99, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 99;
             COMMIT;",
        ))?;
    }

    // Breaking: old daemons ignore structured Prompt content and encoded drafts,
    // sending marker text and losing images. Preserve legacy text rows unchanged.
    if version < 100 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             CREATE TRIGGER IF NOT EXISTS startup_steps_session_deleted AFTER DELETE ON sessions
                 BEGIN DELETE FROM startup_steps WHERE session_id=OLD.session_id
                     AND group_id IS NULL AND json_type(step_json, '$.Prompt.prompt')='array'; END;
             UPDATE schema_compatibility SET minimum_compatible_version = 100 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(100, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 100;
             COMMIT;",
        )?;
    }

    // Breaking: old writers address the singleton preference row and would
    // silently lose profile-specific choices. Preserve its value as the
    // empty-profile fallback while replacing the key with profile_id.
    if version < 101 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot recover a Restart-owned session handoff
    // and would sweep its archive or restore a stale full checkpoint instead.
    if version < 102 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "session_restart_intents",
            "handoff_json",
        )? {
            ""
        } else {
            "ALTER TABLE session_restart_intents ADD COLUMN handoff_json TEXT CHECK(handoff_json IS NULL OR json_valid(handoff_json));"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             UPDATE schema_compatibility SET minimum_compatible_version = 102 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES(102, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 102;
             COMMIT;",
        ))?;
    }

    // Compatible: independent observations have no session/profile foreign
    // keys. Older readers ignore them and older writers leave them intact,
    // including when updating the reset cache or deleting sessions.
    if version < 103 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: older daemons do not maintain SQL-backed pending push
    // findings when resolving reviews. Refuse their reads and writes.
    if version < 104 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN push_findings TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 104 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (104, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 104;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot decode durable OverrideReview actions.
    // Refuse their reads and writes before the new action can be queued.
    if version < 105 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 105 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (105, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 105;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons discard active reviewer groups, per-session
    // reviewer count, and aggregate failure metadata in stored JSON updates.
    if version < 106 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN active_group TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 106 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (106, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 106;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot decode durable SessionReview::Inherit
    // values in stored JSON. Refuse their reads and writes before one is saved.
    if version < 107 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 107 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (107, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 107;
             COMMIT;",
        )?;
    }

    // Breaking: older state validators reject reviewer sessions owned by a
    // managed child. Refuse their reads and writes before saving that shape.
    if version < 108 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 108 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (108, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 108;
             COMMIT;",
        )?;
    }

    // Breaking: older writers cannot preserve pending follow-up and bounded
    // retry state, so a handoff could silently lose coverage or retry forever.
    if version < 109 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN pending_followup INTEGER NOT NULL DEFAULT 0 CHECK(pending_followup IN (0, 1));
             ALTER TABLE turn_review_state ADD COLUMN forward_attempts INTEGER NOT NULL DEFAULT 0 CHECK(forward_attempts BETWEEN 0 AND 255);
             UPDATE schema_compatibility SET minimum_compatible_version = 109 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (109, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 109;
             COMMIT;",
        )?;
    }

    // Breaking: older readers require ActiveReviewGroup `reviewer` and reject
    // SessionReview `reviewers` and retained legacy override fields.
    if version < 110 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 110 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (110, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 110;
             COMMIT;",
        )?;
    }

    // Breaking: older writers would drop a session's Oracle choice on update,
    // and older daemons cannot decode AskOracle actions or Oracle-kind children.
    if version < 111 {
        connection.execute_batch("BEGIN IMMEDIATE;")?;
        if !legacy_schema::table_has_column(connection, "sessions", "oracle")? {
            connection.execute_batch("ALTER TABLE sessions ADD COLUMN oracle INTEGER NOT NULL DEFAULT 1 CHECK(oracle IN (0, 1));")?;
        }
        if !legacy_schema::table_has_column(connection, "sessions", "oracle_choice")? {
            connection.execute_batch("ALTER TABLE sessions ADD COLUMN oracle_choice TEXT CHECK(oracle_choice IS NULL OR json_valid(oracle_choice));")?;
        }
        connection.execute_batch(
            "CREATE TABLE IF NOT EXISTS oracle_preference (
                 profile_id TEXT PRIMARY KEY,
                 enabled INTEGER NOT NULL CHECK(enabled IN (0, 1))
             );
             UPDATE schema_compatibility SET minimum_compatible_version = 111 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (111, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 111;
             COMMIT;",
        )?;
    }

    // Compatible: clearing a nullable override changes no stored shape; older
    // readers and writers already support absent manual titles (as in the compatible
    // turn-profile backfill). Keep the existing compatibility floor.
    if version < 112 {
        let transaction = rusqlite::Transaction::new_unchecked(
            connection,
            rusqlite::TransactionBehavior::Immediate,
        )?;
        {
            let mut candidates = transaction.prepare(
                "SELECT s.session_id, s.title FROM sessions s
                 WHERE s.session_title_override = s.title
                   AND NOT EXISTS (SELECT 1 FROM subagent_sessions a
                                   WHERE a.child_session_id = s.session_id)",
            )?;
            let rows = candidates.query_map([], |row| {
                Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
            })?;
            for row in rows {
                let (id, title) = row?;
                // Creation inputs change during provisioning, moves and bundle
                // renames. Match the approved placeholder shape instead.
                if title.split_once(" via ").is_some_and(|(project, profile)| {
                    !project.is_empty()
                        && !profile.is_empty()
                        && !project.chars().any(char::is_whitespace)
                        && !profile.chars().any(char::is_whitespace)
                }) {
                    // Advance updated_at as a rename does, so SessionWiki's
                    // change token moves and an indexed archive is refreshed.
                    transaction.execute(
                        "UPDATE sessions SET session_title_override = NULL,
                             updated_at = strftime('%Y-%m-%dT%H:%M:%SZ','now')
                         WHERE session_id = ?1",
                        [id],
                    )?;
                }
            }
        }
        transaction.execute_batch(
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (112, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 112;",
        )?;
        transaction.commit()?;
    }

    // Breaking: older daemons reject answered_through in persisted outcome JSON.
    if version < 113 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 113 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (113, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 113;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot decode durable per-finding
    // `override_review` or `set_review_baseline` requests, and never clear the
    // declined findings when a baseline moves, so a later daemon would tell
    // reviewers to skip findings of a scope that no longer exists.
    if version < 114 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE turn_review_state ADD COLUMN declined_findings TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = 114 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (114, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 114;
             COMMIT;",
        )?;
    }

    // Compatible: retire obsolete turn orchestration without changing columns
    // or the push-group format. Older readers can still read and write rows.
    if version < 115 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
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
        connection.execute_batch("BEGIN IMMEDIATE;")?;
        // A prompt sent as a command is stored once per command, so a retried
        // command does not record its prompt again.
        if !legacy_schema::table_has_column(connection, "prompt_history", "command_id")? {
            connection.execute_batch("ALTER TABLE prompt_history ADD COLUMN command_id TEXT;")?;
        }
        connection.execute_batch(
            "CREATE UNIQUE INDEX IF NOT EXISTS prompt_history_command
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
             COMMIT;",
        )?;
    }

    // Compatible: deletes only the `worker_restart_intents` rows of sessions
    // that are `stopped` and hold no target, so no worker can exist to
    // restart. A sub-agent's close left them behind. Older builds read and
    // write these rows per session, only while restarting or observing that
    // session's worker; a stopped session without a target has neither, and
    // a restart that finds no row begins a new one. No column, constraint or
    // stored value changes, so the compatibility floor stays where it is.
    if version < 117 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             DELETE FROM worker_restart_intents
                 WHERE session_id IN (
                     SELECT session_id FROM sessions
                     WHERE state = 'stopped'
                       AND NOT EXISTS (SELECT 1 FROM session_targets
                                       WHERE session_targets.session_id = sessions.session_id));
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (117, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 117;
             COMMIT;",
        )?;
    }

    // Breaking: no table changes, but a sub-agent's prompt outcome now carries
    // what its worker observed (`work_facts`), stored in the materialized
    // session's `last_turn_outcome_json`, which a revision-117 daemon decodes
    // with `deny_unknown_fields` and would refuse; and a finished child's report
    // carries the facts in `mailbox_outbox.event_json`. A revision-117 daemon must
    // not write or read this store once either exists.
    if version < 118 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 118 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (118, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 118;
             COMMIT;",
        )?;
    }

    // Breaking: older daemons cannot honor the accepted credential prohibition
    // and could restore GitHub authentication when resuming or syncing a session.
    if version < 119 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             ALTER TABLE sessions ADD COLUMN no_github_credentials INTEGER NOT NULL DEFAULT 0;
             UPDATE schema_compatibility SET minimum_compatible_version = 119 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (119, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 119;
             COMMIT;",
        )?;
    }

    // Compatible: adds an index only. Reading a parent's child messages joined
    // the outbox to each child by `target_session_id` with no index, scanning
    // every outbox row per child (27 s for a parent with 2,209 children).
    // Older builds read and write the same rows and SQLite maintains the index
    // for them, so the compatibility floor stays where it is.
    if version < 120 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             CREATE INDEX IF NOT EXISTS mailbox_outbox_target
                 ON mailbox_outbox(target_session_id);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (120, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 120;
             COMMIT;",
        )?;
    }

    // Breaking: rows that belong to a session which is gone (deleted, or
    // destroyed with data loss) are removed by triggers in the transaction
    // that removes the session, and an insert for a gone session is ignored,
    // so no ordering of writers can leave one behind. A revision-120 build
    // reads an enqueued event back after inserting it; when a trigger ignores
    // that insert the read fails and rolls back the build's whole write, so
    // older builds must not write this store.
    if version < 121 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }

    // Breaking: physical worker ownership survives logical session deletion.
    // Older writers can erase that evidence and remove a live worker's files.
    if version < 122 {
        let transaction = connection.unchecked_transaction()?;
        transaction.execute_batch(include_str!("environments.sql"))?;
        super::environments::backfill_environments(&transaction)?;
        super::environments::backfill_move_environments(&transaction)?;
        transaction.execute(
            "UPDATE schema_compatibility SET minimum_compatible_version=122 WHERE singleton=1",
            [],
        )?;
        transaction.execute("INSERT INTO schema_migrations(version,applied_at) VALUES (122,strftime('%Y-%m-%dT%H:%M:%fZ','now'))", [])?;
        transaction.pragma_update(None, "user_version", 122)?;
        transaction.commit()?;
    }

    // Breaking: old readers show cleared drafts and old writers bypass revision ordering.
    if version < 123 {
        let transaction = connection.unchecked_transaction()?;
        transaction.execute_batch(
            "CREATE TABLE detached_drafts_v123 (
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
                 WHERE revision IS NOT NULL;",
        )?;
        transaction.execute(
            "UPDATE schema_compatibility SET minimum_compatible_version=123 WHERE singleton=1",
            [],
        )?;
        transaction.execute("INSERT INTO schema_migrations(version,applied_at) VALUES (123,strftime('%Y-%m-%dT%H:%M:%fZ','now'))", [])?;
        transaction.pragma_update(None, "user_version", 123)?;
        transaction.commit()?;
    }

    // Breaking: a session on a Nitro Sandbox host records the new `ssh-nitro`
    // target kind, and older readers treat an unknown kind as impossible
    // (their decoder is `unreachable!` on a kind the CHECK admitted). Refuse
    // their reads and writes before such a row can be stored. Two tables
    // constrain the kind: `session_targets` (revision 98) and the physical
    // ownership ledger `environment_workers` (revision 122). Their rows copy
    // over unchanged; no column is added.
    if version < 124 {
        migrate_nitro_target_kind(connection)?;
    }

    // Compatible: only expression indexes; previous readers and writers
    // keep the same turn bodies, and SQLite maintains them for their writes.
    if version < 125 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             CREATE INDEX IF NOT EXISTS session_turn_usage_completed_time
                 ON session_turn_usage(json_extract(body, '$.completed_at_ms'), session_id);
             CREATE INDEX IF NOT EXISTS materialized_sessions_active_usage
                 ON materialized_sessions(json_extract(active_turn_json, '$.started_at_ms'),
                     session_id, json_extract(active_turn_json, '$.command_id'))
                 WHERE active_turn_json IS NOT NULL;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (125, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 125;
             COMMIT;",
        )?;
    }

    // Breaking once: older snapshot writers delete unsupported sessions they
    // did not load. Revision 126 writers preserve them, so future harness kinds
    // require neither a schema change nor a new compatibility floor.
    if version < 126 {
        remove_harness_constraints(connection)?;
    }

    // Compatible: standalone push tables are neither read nor rewritten by older
    // controllers. No stored session JSON or existing constraints change.
    // Provisional revision: assign the final number when merging this lane.
    if version < 127 {
        connection.execute_batch(concat!("BEGIN IMMEDIATE;", include_str!("web_push.sql"),
            "INSERT INTO schema_migrations(version,applied_at) VALUES (127,strftime('%Y-%m-%dT%H:%M:%fZ','now')); PRAGMA user_version=127; COMMIT;"))?;
    }
    // Compatible: adds the operator-away transition time. Older daemons read
    // and update the table with explicit column lists, so they ignore the
    // column; a store written by an older daemon simply has no timestamp until
    // the next transition. The compatibility floor is unchanged.
    if version < 128 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "operator_away",
            "changed_at_ms",
        )? {
            ""
        } else {
            "ALTER TABLE operator_away ADD COLUMN changed_at_ms INTEGER;"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (128, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 128;
             COMMIT;"
        ))?;
    }
    // Compatible: adds a per-session notification mute. Older daemons read and
    // write sessions with explicit column lists, so the default applies to
    // anything they save; the flag is person-facing only and never gates work.
    if version < 129 {
        let add_column = if super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "notifications_ignored",
        )? {
            ""
        } else {
            "ALTER TABLE sessions ADD COLUMN notifications_ignored INTEGER NOT NULL DEFAULT 0 CHECK(notifications_ignored IN (0,1));"
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (129, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 129;
             COMMIT;"
        ))?;
    }
    // Breaking: `github_watch_items.creator_session_id` may be NULL, which an
    // older daemon decodes as a string and fails on; and interested-session
    // lifecycle rows in `mailbox_outbox.event_json` carry a `recipient` field
    // that an older daemon refuses with `deny_unknown_fields`.
    if version < 130 {
        migrate_github_watch_followers(connection)?;
    }
    // Compatible: older writers preserve this nullable receipt through explicit
    // column lists. The trigger maintains the generation and invalidates receipts
    // when state/error changes, including writes by older daemons.
    if version < 131 {
        let mut add_columns = String::new();
        for (column, definition) in [
            ("dismissed_failure_json", "TEXT"),
            ("failure_generation", "INTEGER NOT NULL DEFAULT 0"),
        ] {
            if !super::legacy_schema::table_has_column(connection, "sessions", column)? {
                add_columns.push_str(&format!(
                    "ALTER TABLE sessions ADD COLUMN {column} {definition};"
                ));
            }
        }
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_columns}
             CREATE TRIGGER IF NOT EXISTS clear_dismissed_failure
             AFTER UPDATE OF state, last_error ON sessions
             WHEN NEW.state IS NOT OLD.state OR NEW.last_error IS NOT OLD.last_error
             BEGIN
                 UPDATE sessions SET dismissed_failure_json = NULL, failure_generation = failure_generation + 1 WHERE session_id = NEW.session_id;
             END;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (131, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 131;
             COMMIT;"
        ))?;
    }
    // Breaking: removes legacy size columns; older writers cannot preserve edits.
    if version < 132 {
        super::container_size::report(super::container_size::migrate(connection)?);
    }
    // Compatible: revision-132 Move writers name columns explicitly, preserving
    // this nullable intent (new rows default NULL). Exact operation-ID matching
    // makes stale IDs inert; retries that reuse an ID invalidate it via trigger.
    // NULL is conservative: cancellation alone never authorizes suspension.
    // Older daemons retain their pre-existing reaper behaviour, including a
    // destructive fallback to an older checkpoint if the Move row is lost.
    // Compatibility means no worse than before; only upgraded daemons fix it.
    if version < 133 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        let add_column = if legacy_schema::table_has_column(
            &transaction,
            "session_moves",
            "close_requested_operation_id",
        )? {
            ""
        } else {
            "ALTER TABLE session_moves ADD COLUMN close_requested_operation_id TEXT NULL;"
        };
        transaction.execute_batch(&format!(
            "{add_column}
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
             PRAGMA user_version=133;"
        ))?;
        transaction.commit()?;
    }
    // Compatible: adds a table that records unfinished session creations.
    // Older daemons never read or write it and leave its rows intact when they
    // rewrite session rows; an older daemon that meets a provisioning session
    // fails it exactly as before, and the new daemon discards a leftover row
    // whose session is no longer creating. The compatibility floor stays.
    if version < 134 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             CREATE TABLE IF NOT EXISTS session_create_intents (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL,
                 remember_launch_choices INTEGER NOT NULL CHECK(remember_launch_choices IN (0, 1)),
                 created_at TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (134, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 134;
             COMMIT;",
        )?;
    }
    // Compatible: old writers name columns; triggers retain their launch kinds too.
    // Leave kinds unknown when the authoritative launch record is gone.
    if version < 135 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(&transaction, "subagent_accounting", "kind")? {
            transaction.execute_batch("ALTER TABLE subagent_accounting ADD COLUMN kind TEXT;")?;
        }
        transaction.execute_batch(
            "CREATE TRIGGER IF NOT EXISTS subagent_accounting_kind_insert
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
             PRAGMA user_version=135;",
        )?;
        transaction.commit()?;
    }
    // Breaking: older daemons cannot decode the writing_brief review phase, a seed's
    // brief, or a brief-writer registration in a stored active review group.
    // Refuse their reads and writes before any can be stored.
    if version < 136 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 136 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (136, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 136;
             COMMIT;",
        )?;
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
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Compatible: older daemons neither read nor write the new push ledger.
    // Their episode tables remain available and the compatibility floor stays put.
    if version < 138 {
        connection.execute_batch(concat!(
            "BEGIN IMMEDIATE;",
            include_str!("web_push_entries.sql"),
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (138, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 138;
             COMMIT;",
        ))?;
    }
    // Compatible: older readers and writers leave the independent alert ledger intact.
    if version < 139 {
        connection.execute_batch(concat!(
            "BEGIN IMMEDIATE;",
            include_str!("alert_events.sql"),
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (139, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version = 139;
             COMMIT;",
        ))?;
    }
    // Compatible: older session deletion also runs this trigger; the indexes only speed
    // its lookups, and no existing data shape changes.
    if version < 140 {
        connection.execute_batch("BEGIN IMMEDIATE;
            CREATE INDEX IF NOT EXISTS push_entries_session ON push_entries(session);
            CREATE TRIGGER IF NOT EXISTS alert_events_session_destroyed AFTER DELETE ON sessions BEGIN
                DELETE FROM alert_events WHERE destination=OLD.session_id OR identity IN
                    (SELECT identity FROM push_entries WHERE session=OLD.session_id);
            END;
            INSERT INTO schema_migrations(version,applied_at) VALUES(140,strftime('%Y-%m-%dT%H:%M:%fZ','now'));
            PRAGMA user_version=140;
            COMMIT;")?;
    }
    // Compatible: these non-unique indexes change only access paths. Older
    // daemons do not name the replaced index, and SQLite maintains the new
    // indexes on their writes. Constraints and stored data are unchanged.
    if version < 141 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Breaking: checkpoint archives now carry the worker's accepted,
    // undelivered mail in their canonical session (archive schema 13). Older
    // daemons reject that field, so they could not resume a session this
    // daemon suspended, and the mail the daemon already marked accepted would
    // be lost with it. Refuse their reads and writes. No table changes.
    if version < 142 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 142 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (142, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 142;
             COMMIT;",
        )?;
    }
    // Breaking: saved permission forms can name their tool call. Older
    // readers reject the new field and cannot replay these forms.
    if version < 143 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 143 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (143, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 143;
             COMMIT;",
        )?;
    }
    // Breaking: older archive readers cannot restore an origin-delta archive
    // after suspend removes its independent clone.
    if version < 144 {
        migrate_origin_delta_archives(connection)?;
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
        let convert =
            if super::legacy_schema::table_has_column(connection, "turn_review_state", "active")? {
                "ALTER TABLE turn_review_state ADD COLUMN open_reviews TEXT NOT NULL DEFAULT '[]';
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
             ALTER TABLE turn_review_state DROP COLUMN active_group;"
            } else {
                ""
            };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {convert}
             UPDATE schema_compatibility SET minimum_compatible_version = 145 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (145, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 145;
             COMMIT;"
        ))?;
    }
    // Breaking: checkpoint archives now carry worker-owned native-session-use
    // evidence in their canonical session (archive schema 15). Older daemons
    // reject that field (`deny_unknown_fields`), so they cannot read or resume
    // sessions suspended by this daemon. Refuse their reads and writes. No
    // table changes.
    if version < 146 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
             UPDATE schema_compatibility SET minimum_compatible_version = 146 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (146, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 146;
             COMMIT;",
        )?;
    }
    // Breaking: persists typed suspend consent (`closing_consent`) on `sessions`
    // when entering `Closing`. Older daemons do not read this column, so crash
    // recovery on a pre-147 daemon would checkpoint a `without_checkpoint` close
    // or discard without the user's `Shown` consent list.
    if version < 147 {
        let add_col = if !super::legacy_schema::table_has_column(
            connection,
            "sessions",
            "closing_consent",
        )? {
            "ALTER TABLE sessions ADD COLUMN closing_consent TEXT CHECK(closing_consent IS NULL OR json_valid(closing_consent));"
        } else {
            ""
        };
        connection.execute_batch(&format!(
            "BEGIN IMMEDIATE;
             {add_col}
             UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (147, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 147;
             COMMIT;"
        ))?;
    }
    // Compatible: adds the `host_snapshot_cache` table to track host-side
    // snapshot archive copies for resume reuse, Destroy cleanup, and 48-hour
    // expiry. Older revision-147 daemons ignore the new table and no existing
    // schema or data changes.
    if version < 148 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Breaking: replaces `MoveOperation` shape (cross-target/in-place phases,
    // transport grants, in-place state) and adds `ec2_move_grants` and
    // `daemon_instance_metadata`. Older daemons decode `MoveOperation` with
    // `deny_unknown_fields` and treat decode failure as no intent, risking
    // overlooking active moves and their grants.
    if version < 149 {
        connection.execute_batch(
            "BEGIN IMMEDIATE;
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
             COMMIT;",
        )?;
    }
    // Compatible: older readers ignore the new nullable columns. Older writers
    // name columns explicitly, so a category this build records survives their
    // inserts and updates. The compatibility floor stays at 149.
    if version < 150 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(&transaction, "session_turn_selections", "category")? {
            transaction
                .execute_batch("ALTER TABLE session_turn_selections ADD COLUMN category TEXT;")?;
        }
        if !legacy_schema::table_has_column(&transaction, "subagent_accounting", "category")? {
            transaction
                .execute_batch("ALTER TABLE subagent_accounting ADD COLUMN category TEXT;")?;
        }
        transaction.execute_batch(
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (150, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=150;",
        )?;
        transaction.commit()?;
    }
    // Breaking: older writers drop `sessions.supervisors` on update and older
    // readers reject `supervisor: true` in `subagent_sessions.record_json` due
    // to `deny_unknown_fields`. Raise `minimum_compatible_version` to 151 in
    // the same transaction.
    if version < 151 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(&transaction, "sessions", "supervisors")? {
            transaction.execute_batch(
                "ALTER TABLE sessions ADD COLUMN supervisors INTEGER NOT NULL DEFAULT 0;",
            )?;
        }
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS supervisor_preference (
                 profile_id TEXT PRIMARY KEY,
                 enabled INTEGER NOT NULL
             );
             UPDATE schema_compatibility
                 SET minimum_compatible_version = 151
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (151, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=151;",
        )?;
        if !legacy_schema::table_has_column(&transaction, "session_contexts", "profile_id")? {
            transaction
                .execute_batch("ALTER TABLE session_contexts ADD COLUMN profile_id TEXT;")?;
        }
        transaction.execute_batch(
            "UPDATE session_contexts
                 SET profile_id = (SELECT last_profile FROM sessions
                                   WHERE sessions.session_id = session_contexts.session_id)
                 WHERE profile_id IS NULL;",
        )?;
        transaction.commit()?;
    }
    // Breaking: revision-151 placement writes would rebind a target-bearing
    // owned child to its parent's environment. Older strict record_json readers
    // also reject resume_with_parent. Fold the legacy supervisor switches into
    // the Mjolnir policy without removing the old schema or runtime switches.
    if version < 152 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        migrate_orchestrator_policies(&transaction)?;
        transaction.execute(
            "UPDATE schema_compatibility SET minimum_compatible_version = ?1 WHERE singleton = 1",
            [152],
        )?;
        transaction.execute_batch(
            "INSERT INTO schema_migrations(version, applied_at)
                 VALUES (152, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=152;",
        )?;
        transaction.commit()?;
    }
    // Revision 153 is breaking: older readers cannot resolve spilled bodies,
    // and older writers can replace the body without clearing its detail pointer.
    if version < 153 {
        migrate_transcript_metadata_v153(connection)?;
    }
    // Compatible: deduplicates identical legacy drafts while preserving user
    // text, the schema and the revisioned terminal draft contract.
    if version < 154 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "DELETE FROM detached_drafts AS legacy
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
             PRAGMA user_version=154;",
        )?;
        transaction.commit()?;
    }
    // Revision 155 is breaking: older daemons restage sessions without updating
    // staged_aws_profile, leaving it out of sync with aws-config and AWS_PROFILE.
    // The restart intent carries that selection until the worker is ready.
    if version < 155 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(&transaction, "sessions", "staged_aws_profile")? {
            transaction
                .execute_batch("ALTER TABLE sessions ADD COLUMN staged_aws_profile TEXT;")?;
        }
        if !legacy_schema::table_has_column(
            &transaction,
            "worker_restart_intents",
            "staged_aws_profile",
        )? {
            transaction.execute_batch(
                "ALTER TABLE worker_restart_intents ADD COLUMN staged_aws_profile TEXT;",
            )?;
        }
        transaction.execute_batch(
            "UPDATE schema_compatibility
                 SET minimum_compatible_version = 155 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (155, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=155;",
        )?;
        transaction.commit()?;
    }
    // Revision 156 is breaking: older daemons ignore `region` and `aws_profile`
    // on ec2_move_grants and would query or reconcile non-default-region grants
    // against the wrong AWS region/profile.
    if version < 156 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        for column in ["region", "aws_profile"] {
            if !legacy_schema::table_has_column(&transaction, "ec2_move_grants", column)? {
                transaction.execute_batch(&format!(
                    "ALTER TABLE ec2_move_grants ADD COLUMN {column} TEXT;"
                ))?;
            }
        }
        transaction.execute_batch(
            "UPDATE schema_compatibility
                 SET minimum_compatible_version = 156 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (156, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=156;",
        )?;
        transaction.commit()?;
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
    // probes; no large blob table is scanned. Existing `sessions.project_directory` values stay: a
    // legacy sub-agent whose parent is gone has no other record of its path.
    if version < 157 {
        // The rewrite below frees pages that held resolved secrets: zero them,
        // and drop the log frames that still hold the earlier page images.
        // Both cost in proportion to the rows rewritten, unlike a `VACUUM` of
        // a store that is gigabytes of transcripts. A reader holding the log
        // leaves the truncation to the repair that follows this upgrade.
        let _secure_delete = super::target_secrets::SecureDelete::enable(connection)?;
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        // Reviewer launches recorded the profile's resolved environment, which
        // the launch now takes from the live profile.
        let scrubbed = transaction.execute(
            "UPDATE subagent_sessions
                SET record_json = json_remove(record_json, '$.reviewer_launch.environment')
              WHERE json_type(record_json, '$.reviewer_launch.environment') IS NOT NULL",
            [],
        )?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS target_secret_scrub_pending (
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
             PRAGMA user_version=157;",
        )?;
        transaction.commit()?;
        if scrubbed > 0 {
            super::target_secrets::truncate_wal(connection, "migration 157")?;
        }
    }
    // Revision 158 is compatible: additive Move credential authority, ignored
    // by older readers/writers; existing rows and formats remain unchanged.
    if version < 158 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS pending_retired_logins (
                 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 operation_id TEXT NOT NULL CHECK(length(trim(operation_id)) > 0),
                 source_profile_id TEXT NOT NULL CHECK(length(trim(source_profile_id)) > 0),
                 harness_kind TEXT NOT NULL CHECK(length(trim(harness_kind)) > 0),
                 store_id TEXT NOT NULL CHECK(length(trim(store_id)) > 0),
                 PRIMARY KEY (session_id, operation_id)
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (158, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=158;",
        )?;
        transaction.commit()?;
    }
    // Revision 159 is breaking: sessions.closing_consent JSON may include
    // history_only, which older daemons reject via deny_unknown_fields during crash recovery.
    // O(1): only compatibility metadata changes; no session rows are scanned.
    if version < 159 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 159 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (159, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=159;",
        )?;
        transaction.commit()?;
    }
    // Revision 160 is breaking: session_checkpoints.archive_path holds a bare
    // file name for archives under sessions/ so the store resolves them in
    // whatever directory it now lives in. Older binaries read the column
    // verbatim and reject a relative archive path on resume.
    // O(1) on large tables: session_checkpoints has one small row per suspended session.
    if version < 160 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if let Some(sessions_root) = sessions_root {
            super::state_io::relativize_checkpoint_archive_paths(&transaction, sessions_root)?;
        }
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 160 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (160, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=160;",
        )?;
        transaction.commit()?;
    }
    // Revision 161 is breaking: it adds the nullable `machine_id` placement
    // column to `session_targets` and `environment_workers`. Older binaries
    // rewrite `session_targets` with DELETE plus INSERT and would drop the
    // column on every session save. `environment_workers` alone would be
    // compatible, because its writer upserts named columns and keeps the rest.
    // O(1) DDL plus an update of the two small placement tables: local rows get
    // `'local'` here; SSH and legacy EC2 rows stay NULL until the daemon fills
    // them from the target template at load.
    if version < 161 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        for table in ["session_targets", "environment_workers"] {
            if !super::legacy_schema::table_has_column(&transaction, table, "machine_id")? {
                transaction
                    .execute_batch(&format!("ALTER TABLE {table} ADD COLUMN machine_id TEXT;"))?;
            }
        }
        transaction.execute_batch(
            "UPDATE session_targets SET machine_id = 'local'
                 WHERE machine_id IS NULL
                   AND kind IN ('local-bare','local-podman','local-docker','apple-container');
             UPDATE environment_workers SET machine_id = 'local'
                 WHERE machine_id IS NULL
                   AND kind IN ('local-bare','local-podman','local-docker','apple-container');
             UPDATE schema_compatibility SET minimum_compatible_version = 161 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (161, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=161;",
        )?;
        transaction.commit()?;
    }
    // Revision 162 is breaking: store_fence marks a store that was moved to
    // another machine. Older binaries do not read it and would start a daemon
    // on a fenced store, so the floor rises in the same transaction.
    // O(1): one new empty table; no existing row is touched.
    if version < 162 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS store_fence (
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
             PRAGMA user_version=162;",
        )?;
        transaction.commit()?;
    }
    // Revision 163 is breaking: older readers cannot decode host-bare placements,
    // and older writers would discard their additional fields.
    if version < 163 {
        migrate_host_bare_target_kind(connection)?;
    }
    // Revision 164 is breaking: older readers ignore pinned legacy project-memory
    // identities and compute different directories after migration. O(1) DDL.
    if version < 164 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS session_memory_keys (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 memory_key TEXT NOT NULL CHECK(length(trim(memory_key)) > 0)
             ) STRICT;
             UPDATE schema_compatibility SET minimum_compatible_version = 164 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (164, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=164;",
        )?;
        transaction.commit()?;
    }
    // Revision 165 is breaking: the report triggers that mirrored a child's
    // recorded report directory into its environment are removed. An older
    // writer would record the child's directory but, with no trigger, stop
    // recording the environment's obligation to capture and remove it, so its
    // writes would silently lose data the next writer reads.
    if version < 165 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        // The existing ledger rows name the environment that was bound when
        // each report directory was written. Re-deriving them from today's
        // bindings would move an old path into a new environment whose
        // target never held it.
        transaction.execute_batch(
            "DROP TRIGGER IF EXISTS environment_report_registered;
             DROP TRIGGER IF EXISTS environment_report_updated;
             UPDATE schema_compatibility SET minimum_compatible_version = 165 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (165, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=165;",
        )?;
        transaction.commit()?;
    }
    // Revision 166 is compatible: additive sidecar tables are ignored by 165
    // readers and writers; creation is O(1) DDL.
    if version < 166 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch("CREATE TABLE IF NOT EXISTS role_assignment_state (id INTEGER PRIMARY KEY CHECK (id = 1), snapshot_json TEXT NOT NULL, updated_at_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS role_assignment_changes (id INTEGER PRIMARY KEY AUTOINCREMENT, changed_at_ms INTEGER NOT NULL, summary TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_role_assignment_changes_time ON role_assignment_changes (changed_at_ms);
            INSERT INTO schema_migrations(version, applied_at) VALUES (166, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version=166;")?;
        transaction.commit()?;
    }
    // Breaking: removes classifications and creator/lifecycle columns, replacing
    // them with per-session subscriptions, tool cursors and self-actions.
    if version < 167 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!(r#"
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
            CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN {deleted} END;
            CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN {destroyed} END;
            CREATE TRIGGER github_watch_subscriptions_live_session BEFORE INSERT ON github_watch_subscriptions WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id=NEW.session_id AND state <> 'destroyed-with-data-loss') BEGIN SELECT RAISE(IGNORE); END;
            CREATE TRIGGER github_watch_self_actions_live_session BEFORE INSERT ON github_watch_self_actions WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id=NEW.session_id AND state <> 'destroyed-with-data-loss') BEGIN SELECT RAISE(IGNORE); END;
            UPDATE schema_compatibility SET minimum_compatible_version = 167 WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES (167, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version=167;
        "#, deleted = gone_session_rows_v167_sql("OLD"), destroyed = gone_session_rows_v167_sql("NEW")))?;
        transaction.commit()?;
    }
    // Breaking: older writers would advance projections without the mailbox sidecar.
    if version < 168 {
        let transaction = connection.unchecked_transaction()?;
        transaction.execute_batch(r#"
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
        "#)?;
        transaction.commit()?;
    }
    // Revision 169 is breaking: session_moves.operation_json may include
    // `in_place_destination_committed` when a cross-harness in-place Move
    // commits on disk before transcript handoff completes. Older daemons
    // reject that field via `deny_unknown_fields` and would skip the
    // unresolved Move and lose dispatch-fence ownership.
    // O(1): only compatibility metadata changes; no Move rows are scanned.
    if version < 169 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 169 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (169, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=169;",
        )?;
        transaction.commit()?;
    }
    // Revision 170 is compatible: an additive preference table that older
    // readers and writers leave untouched.
    if version < 170 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS quota_preferred_profiles (
                 profile_id TEXT PRIMARY KEY NOT NULL
             );
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (170, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=170;",
        )?;
        transaction.commit()?;
    }
    // Revision 171 is compatible: older writers leave this additive table untouched.
    if version < 171 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(r#"CREATE TABLE IF NOT EXISTS guardian_reviews (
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
PRAGMA user_version=171;"#)?;
        transaction.commit()?;
    }
    // Revision 172 is compatible: older readers and writers leave the additive mirror table untouched.
    if version < 172 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch("CREATE TABLE IF NOT EXISTS session_mirrors (
            session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL,
            capture_ordinal INTEGER NOT NULL,
            published_at TEXT NOT NULL,
            build_dir TEXT NOT NULL,
            manifest_json TEXT NOT NULL
        );
        INSERT INTO schema_migrations(version, applied_at) VALUES (172, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
        PRAGMA user_version=172;")?;
        transaction.commit()?;
    }
    // Breaking: once suspend stops writing archives, older daemons would see a
    // mirror-only suspended session as having no checkpoint. The narrow sidecar
    // keeps the seal separate from the large manifest and identifies its generation.
    if version < MIRROR_SEAL_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("CREATE TABLE IF NOT EXISTS session_mirror_seals (
            session_id TEXT PRIMARY KEY REFERENCES session_mirrors(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL
        );
        CREATE TABLE IF NOT EXISTS session_suspend_generations (
            session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
            generation INTEGER NOT NULL
        );
        UPDATE schema_compatibility SET minimum_compatible_version = {MIRROR_SEAL_REVISION} WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES ({MIRROR_SEAL_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
        PRAGMA user_version={MIRROR_SEAL_REVISION};"))?;
        transaction.commit()?;
    }
    // Revision 174 is compatible: an additive sidecar that records the
    // worker-owned steering state at the projection frontier, so a dead
    // worker's uncertain hold is known without re-deriving its state machine.
    // Older writers leave it untouched; a stale frontier falls back.
    if version < 174 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS session_steering (
                 session_id TEXT PRIMARY KEY REFERENCES materialized_sessions(session_id) ON DELETE CASCADE,
                 through_ordinal INTEGER NOT NULL CHECK(through_ordinal >= 0),
                 through_digest TEXT NOT NULL
                     CHECK(length(through_digest) = 64 AND through_digest NOT GLOB '*[^0-9a-f]*'),
                 steering_json TEXT NOT NULL
             ) STRICT;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (174, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=174;",
        )?;
        transaction.commit()?;
    }
    // Revision 175 is compatible: an additive queue of public failure
    // notices that survives worker replacement. Older builds ignore it; the
    // rows remain for a newer build to deliver.
    if version < 175 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS session_notices (
                 command_id TEXT PRIMARY KEY,
                 session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
                 text TEXT NOT NULL,
                 created_at_ms INTEGER NOT NULL
             ) STRICT;
             CREATE INDEX IF NOT EXISTS session_notices_session
                 ON session_notices(session_id, created_at_ms);
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (175, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=175;",
        )?;
        transaction.commit()?;
    }
    // Breaking: older SubagentRecord and spawn-action readers reject the new
    // provenance JSON field; older work-fact readers also require the removed
    // HEAD subject. No table rewrite or live data scan is needed.
    if version < SPAWN_WORKTREE_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("UPDATE schema_compatibility SET minimum_compatible_version = {SPAWN_WORKTREE_REVISION} WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES ({SPAWN_WORKTREE_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version={SPAWN_WORKTREE_REVISION};"))?;
        transaction.commit()?;
    }
    // Revision 177 is compatible: old explicit-column writers preserve this column.
    if version < 177 {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        let add_column = if super::legacy_schema::table_has_column(
            &transaction,
            "turn_review_state",
            "review_chains",
        )? {
            ""
        } else {
            "ALTER TABLE turn_review_state ADD COLUMN review_chains TEXT;"
        };
        transaction.execute_batch(&format!(
            "{add_column}
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (177, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version=177;"
        ))?;
        transaction.commit()?;
    }
    // Revision 178 is breaking: older readers cannot complete a history-only suspend intent.
    if version < HISTORY_ONLY_INTENT_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !super::legacy_schema::table_has_column(
            &transaction,
            "session_suspend_generations",
            "history_only",
        )? {
            transaction.execute_batch("ALTER TABLE session_suspend_generations ADD COLUMN history_only INTEGER NOT NULL DEFAULT 0;")?;
        }
        transaction.execute_batch(&format!("UPDATE schema_compatibility SET minimum_compatible_version = {HISTORY_ONLY_INTENT_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({HISTORY_ONLY_INTENT_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={HISTORY_ONLY_INTENT_REVISION};"))?;
        transaction.commit()?;
    }
    // Revision 179 is breaking relative to floor 178: an older daemon's SQL
    // can mark an attempted row accepted without checking its attempt ID,
    // including after restore supersedes it, suppressing the needed re-offer.
    // This narrow sidecar leaves the large outbox payload layout untouched.
    if version < MAILBOX_ATTEMPT_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("CREATE TABLE IF NOT EXISTS mailbox_delivery_attempts (
            event_key TEXT PRIMARY KEY REFERENCES mailbox_outbox(event_key) ON DELETE CASCADE,
            attempt_id TEXT NOT NULL,
            command_id TEXT NOT NULL,
            uncertain_reason TEXT
        ) STRICT;
        CREATE INDEX IF NOT EXISTS mailbox_delivery_attempts_uncertain ON mailbox_delivery_attempts(uncertain_reason) WHERE uncertain_reason IS NOT NULL;
        UPDATE schema_compatibility SET minimum_compatible_version = {MAILBOX_ATTEMPT_REVISION} WHERE singleton = 1;
        INSERT INTO schema_migrations(version, applied_at) VALUES ({MAILBOX_ATTEMPT_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
        PRAGMA user_version={MAILBOX_ATTEMPT_REVISION};"))?;
        transaction.commit()?;
    }
    // Breaking: older readers cannot recover mirror-only Move and Restart intents.
    if version < LIFECYCLE_MIRROR_INTENT_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("UPDATE schema_compatibility SET minimum_compatible_version = {LIFECYCLE_MIRROR_INTENT_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({LIFECYCLE_MIRROR_INTENT_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={LIFECYCLE_MIRROR_INTENT_REVISION};"))?;
        transaction.commit()?;
    }
    // Breaking: older writers can apply pages without checking the generation.
    if version < PROJECTION_GENERATION_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(
            &transaction,
            "materialized_sessions",
            "projection_generation",
        )? {
            transaction.execute_batch("ALTER TABLE materialized_sessions ADD COLUMN projection_generation INTEGER NOT NULL DEFAULT 0;")?;
        }
        transaction.execute_batch(&format!("UPDATE schema_compatibility SET minimum_compatible_version = {PROJECTION_GENERATION_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({PROJECTION_GENERATION_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={PROJECTION_GENERATION_REVISION};"))?;
        transaction.commit()?;
    }
    // Compatible: nullable metadata; older named-column writers leave it NULL.
    if version < TURN_SELECTION_START_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        if !legacy_schema::table_has_column(
            &transaction,
            "session_turn_selections",
            "started_at_ms",
        )? {
            transaction.execute_batch(
                "ALTER TABLE session_turn_selections ADD COLUMN started_at_ms INTEGER;",
            )?;
        }
        transaction.execute_batch(&format!("INSERT INTO schema_migrations(version, applied_at) VALUES ({TURN_SELECTION_START_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={TURN_SELECTION_START_REVISION};"))?;
        transaction.commit()?;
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
    if version < NATIVE_CONVERSATION_LOG_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("CREATE TABLE IF NOT EXISTS session_native_conversations(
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
            INSERT INTO schema_migrations(version, applied_at) VALUES ({NATIVE_CONVERSATION_LOG_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version={NATIVE_CONVERSATION_LOG_REVISION};"))?;
        transaction.commit()?;
    }
    // Breaking, O(1): closing_consent JSON may contain interrupt, which older
    // daemons reject via deny_unknown_fields during crash recovery.
    if version < INTERRUPT_CONSENT_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("UPDATE schema_compatibility SET minimum_compatible_version = {INTERRUPT_CONSENT_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({INTERRUPT_CONSENT_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={INTERRUPT_CONSENT_REVISION};"))?;
        transaction.commit()?;
    }
    // Breaking, O(1): revision-184 writers can rewind without clearing the result.
    if version < COMMAND_RESULTS_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!(
            "ALTER TABLE materialized_sessions ADD COLUMN last_command_result_json TEXT;
             UPDATE schema_compatibility SET minimum_compatible_version = {COMMAND_RESULTS_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({COMMAND_RESULTS_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={COMMAND_RESULTS_REVISION};"
        ))?;
        transaction.commit()?;
    }
    // Breaking: older writers cannot preserve close intent through lifecycle changes.
    if version < CLOSE_KIND_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!("ALTER TABLE sessions ADD COLUMN close_kind TEXT;
            UPDATE sessions SET close_kind = 'suspend' WHERE state = 'destroying' AND (EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id = sessions.session_id) OR (EXISTS(SELECT 1 FROM session_checkpoints WHERE session_id = sessions.session_id) AND NOT EXISTS(SELECT 1 FROM environments WHERE owner_session_id = sessions.session_id AND phase = 'retiring')) OR session_id IN (SELECT child_session_id FROM subagent_sessions WHERE COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) = 1));
            UPDATE sessions SET close_kind = 'close' WHERE state = 'destroying' AND close_kind IS NULL;
            UPDATE sessions SET close_kind = 'close' WHERE state = 'stopped' AND session_id IN (SELECT child_session_id FROM subagent_sessions WHERE COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) = 0);
            UPDATE sessions SET close_kind = 'suspend' WHERE state = 'stopped' AND close_kind IS NULL;
            UPDATE schema_compatibility SET minimum_compatible_version = {CLOSE_KIND_REVISION} WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES ({CLOSE_KIND_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version={CLOSE_KIND_REVISION};"))?;
        transaction.commit()?;
    }
    // Breaking, O(1): a Windows SSH host's `os` lives in the serialized
    // runtime settings (`environment_workers.runtime_json`), which an older
    // daemon rewrites without it, so the session would then run POSIX commands
    // on a Windows host. No stored row changes.
    if version < WINDOWS_SSH_TARGET_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!(
            "UPDATE schema_compatibility SET minimum_compatible_version = {WINDOWS_SSH_TARGET_REVISION} WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at) VALUES ({WINDOWS_SSH_TARGET_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
             PRAGMA user_version={WINDOWS_SSH_TARGET_REVISION};"
        ))?;
        transaction.commit()?;
    }
    // Breaking, O(1): an older writer's `/clear` and session removal would not
    // delete query subscriptions.
    if version < GITHUB_QUERY_REVISION {
        let transaction =
            Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
        transaction.execute_batch(&format!(r#"
            CREATE TABLE github_query_subscriptions(id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, owner TEXT NOT NULL, repo TEXT NOT NULL, follow INTEGER NOT NULL, clear_ordinal INTEGER NOT NULL, created_at TEXT NOT NULL, query TEXT NOT NULL) STRICT;
            CREATE INDEX github_query_subscriptions_session ON github_query_subscriptions(session_id);
            CREATE TABLE github_query_requests(session_id TEXT NOT NULL, request_id TEXT NOT NULL, subscription_id INTEGER NOT NULL, PRIMARY KEY(session_id, request_id)) STRICT;
            CREATE TABLE github_query_cancellations(session_id TEXT NOT NULL, subscription_id INTEGER NOT NULL, PRIMARY KEY(session_id, subscription_id)) STRICT;
            CREATE INDEX github_query_subscriptions_repo ON github_query_subscriptions(owner, repo);
            DROP TRIGGER IF EXISTS session_rows_deleted;
            DROP TRIGGER IF EXISTS session_rows_destroyed;
            CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN {deleted} END;
            CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN {destroyed} END;
            UPDATE schema_compatibility SET minimum_compatible_version = {GITHUB_QUERY_REVISION} WHERE singleton = 1;
            INSERT INTO schema_migrations(version, applied_at) VALUES ({GITHUB_QUERY_REVISION}, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
            PRAGMA user_version={GITHUB_QUERY_REVISION};
        "#, deleted = gone_session_rows_v188_sql("OLD"), destroyed = gone_session_rows_v188_sql("NEW")))?;
        transaction.commit()?;
    }
    let recorded: Option<i64> =
        connection.query_row("SELECT max(version) FROM schema_migrations", [], |row| {
            row.get(0)
        })?;
    if recorded != Some(SCHEMA_VERSION) {
        bail!(
            "Mjolnir database migration ledger {:?} does not match schema {}",
            recorded,
            SCHEMA_VERSION
        );
    }
    if let Some(tuning) = tuning {
        tuning.finish()?;
    }
    if version < SCHEMA_VERSION {
        tracing::info!(
            from_revision = version,
            to_revision = SCHEMA_VERSION,
            elapsed_ms = started.elapsed().as_millis() as u64,
            "database migrations applied"
        );
    }
    Ok(())
}

/// Trigger body that removes a gone session's rows. `gone` is `OLD` or `NEW`.
///
/// A watch the session created keeps going with no creator while another live
/// session is interested in the item, and a creator-less watch the session was
/// following is deleted with its last follower. The classification rows are
/// deleted last because the follower tests read them.
fn gone_session_rows_v130_sql(gone: &str) -> String {
    let id = format!("{gone}.session_id");
    let watches = format!("DELETE FROM github_watch_items
        WHERE (creator_session_id = {id} OR (creator_session_id IS NULL AND EXISTS
            (SELECT 1 FROM github_watch_classifications f WHERE f.owner = github_watch_items.owner
             AND f.repo = github_watch_items.repo AND f.number = github_watch_items.number AND f.session_id = {id})))
        AND NOT EXISTS (SELECT 1 FROM github_watch_classifications c JOIN sessions s ON s.session_id = c.session_id
            WHERE c.owner = github_watch_items.owner AND c.repo = github_watch_items.repo
            AND c.number = github_watch_items.number AND c.interested = 1 AND c.created = 0
            AND c.session_id <> {id} AND s.state <> 'destroyed-with-data-loss');
        UPDATE github_watch_items SET creator_session_id = NULL WHERE creator_session_id = {id};");
    format!(
        "DELETE FROM mailbox_outbox WHERE target_session_id = {id};
             {watches}
             DELETE FROM github_watch_classifications WHERE session_id = {id};
             DELETE FROM github_watch_classification_failures WHERE session_id = {id};"
    )
}

fn gone_session_rows_v167_sql(gone: &str) -> String {
    let id = format!("{gone}.session_id");
    format!("DELETE FROM mailbox_outbox WHERE target_session_id = {id};
        DELETE FROM github_watch_subscriptions WHERE session_id = {id};
        DELETE FROM github_watch_self_actions WHERE session_id = {id};
        DELETE FROM github_watch_tool_cursors WHERE session_id = {id};
        DELETE FROM github_watch_items WHERE NOT EXISTS (SELECT 1 FROM github_watch_subscriptions s WHERE s.owner = github_watch_items.owner AND s.repo = github_watch_items.repo AND s.number = github_watch_items.number);")
}

/// Revision 188 adds the session's GitHub query subscriptions, their requests
/// and cancellation records to the rows a gone session leaves behind.
fn gone_session_rows_v188_sql(gone: &str) -> String {
    format!(
        "{} DELETE FROM github_query_subscriptions WHERE session_id = {gone}.session_id;
         DELETE FROM github_query_cancellations WHERE session_id = {gone}.session_id;
         DELETE FROM github_query_requests WHERE session_id = {gone}.session_id;",
        gone_session_rows_v167_sql(gone)
    )
}

/// Migration 130: a PR watch may have no creator, and records its latest
/// lifecycle event.
///
/// A watch row now exists for every PR with at least one interested session,
/// including PRs another account opened (merge batches). SQLite cannot drop
/// `NOT NULL`, so the table is rebuilt with a nullable `creator_session_id` and
/// four `lifecycle_*` columns: the most recent lifecycle event's base key,
/// serialized `MailboxEventBody` (recipient `Creator`), causing GitHub login and
/// timestamp. A session that is classified after the event was committed reads
/// them to be told. The session-row triggers name this table, and SQLite refuses
/// to rename a table while a trigger names a missing one, so they are dropped
/// first and recreated afterwards. Every PR that already has an interested
/// session and no watch gets a creator-less one, whose cursors start at the
/// second of the migration (GitHub's timestamps have no finer precision, and an
/// event in that second must still compare as not earlier), so a PR a session was told about before the upgrade reports what
/// happens next without replaying its history. Revision 121's rule changes in one way: a
/// watch loses its creator, and is deleted only when no live interested
/// session remains.
fn migrate_github_watch_followers(connection: &Connection) -> Result<()> {
    let transaction = connection.unchecked_transaction()?;
    transaction.execute_batch(&format!(
        "DROP TRIGGER IF EXISTS session_rows_deleted;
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
             {deleted}
         END;
         CREATE TRIGGER session_rows_destroyed
             AFTER UPDATE OF state ON sessions
             WHEN NEW.state = 'destroyed-with-data-loss' BEGIN
             {destroyed}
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
         PRAGMA user_version = 130;",
        deleted = gone_session_rows_v130_sql("OLD"),
        destroyed = gone_session_rows_v130_sql("NEW"),
    ))?;
    transaction.commit()?;
    Ok(())
}

/// Revision 163 moves evolving target-kind checks into Rust decoding.
fn migrate_host_bare_target_kind(connection: &Connection) -> Result<()> {
    struct ForeignKeysGuard<'a>(&'a Connection);
    impl Drop for ForeignKeysGuard<'_> {
        fn drop(&mut self) {
            if let Err(error) = self.0.execute_batch("PRAGMA foreign_keys = ON;") {
                tracing::error!(%error, "failed to restore foreign key enforcement");
            }
        }
    }
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let _guard = ForeignKeysGuard(connection);
    let transaction =
        Transaction::new_unchecked(connection, rusqlite::TransactionBehavior::Immediate)?;
    transaction.execute_batch(
        "CREATE TABLE session_targets_v163 (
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
         CREATE INDEX environment_workers_environment ON environment_workers(environment_id, worker_session_id, lease_id);"
    )?;
    ensure!(
        !has_foreign_key_violation_for_tables(
            &transaction,
            &["session_targets", "environment_workers"]
        )?,
        "foreign key violation in host-bare migration"
    );
    transaction.execute_batch("UPDATE schema_compatibility SET minimum_compatible_version = 163 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at) VALUES (163, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version=163;")?;
    transaction.commit()?;
    Ok(())
}

/// Migration 124: admit `'ssh-nitro'` in the target-kind constraints of
/// `session_targets` and `environment_workers`.
///
/// SQLite cannot widen a CHECK in place, so each table is rebuilt. Foreign keys
/// are off while it happens: `environments.target_lease_id` references
/// `environment_workers` with `ON DELETE SET NULL`, and dropping the old table
/// with enforcement on would clear every environment's lease. The revision-98
/// and revision-122 definitions are not edited; this rebuild is the new
/// revision that supersedes them.
fn migrate_nitro_target_kind(connection: &Connection) -> Result<()> {
    const KINDS: &str = "'local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro'";
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        transaction.execute_batch(&format!(
            "CREATE TABLE session_targets_v124 (
                 session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                 kind TEXT NOT NULL CHECK(kind IN ({KINDS})),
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
                 kind TEXT NOT NULL CHECK(kind IN ({KINDS})),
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
             CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);"
        ))?;
        ensure!(
            !has_foreign_key_violation_for_tables(
                &transaction,
                &["session_targets", "environment_workers"],
            )?,
            "foreign key violation in the Nitro target-kind migration"
        );
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 124
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (124, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 124;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration.context("migrate the target-kind constraints for Nitro sandboxes")?;
    restored.context("restore foreign key enforcement after the Nitro target-kind migration")?;
    Ok(())
}

/// Migration 53: rebuild `sessions` so its `state` constraint admits
/// `'parked'`. SQLite cannot alter a CHECK constraint, so the table is copied
/// into one declared with the new constraint, the way migration 32
/// (`migrate_zcode_harness_kind`) did. The table's own stored definition is
/// edited, so every column later migrations added is kept as it is. A store
/// whose constraint already admits the value is only stamped.
fn migrate_parked_session_state(connection: &Connection) -> Result<()> {
    const BEFORE: &str = "'stopped','lost',";
    const AFTER: &str = "'stopped','parked','lost',";
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        let sql: String = transaction.query_row(
            "SELECT sql FROM sqlite_schema WHERE type='table' AND name='sessions'",
            [],
            |row| row.get(0),
        )?;
        let (_, definition) = sql
            .split_once('(')
            .context("missing sessions table definition")?;
        if !definition.contains(AFTER) {
            ensure!(
                definition.matches(BEFORE).count() == 1,
                "unexpected sessions state constraint"
            );
            let definition = definition.replace(BEFORE, AFTER);
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name='sessions'
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE sessions_parked_v53 ({definition};
                 INSERT INTO sessions_parked_v53 SELECT * FROM sessions;
                 DROP TABLE sessions;
                 ALTER TABLE sessions_parked_v53 RENAME TO sessions;"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
            ensure!(
                !has_foreign_key_violation_for_tables(&transaction, &["sessions"])?,
                "foreign key violation in the parked-state migration"
            );
        }
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 53
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (53, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 53;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration.context("migrate the sessions state constraint for parked sub-agents")?;
    restored.context("restore foreign key enforcement after the parked-state migration")?;
    Ok(())
}

/// Migration 74: admit `'opencode'` in the harness-kind constraints of
/// `sessions` and `hidden_native_sessions`, the way migrations 27 (Muse) and
/// 32 (ZCode) admitted their kinds. SQLite cannot widen a CHECK constraint in
/// place, so each table is rebuilt from its stored definition, which keeps
/// every column and trigger later migrations added.
///
/// Breaking: older daemons skip a session whose harness they do not know when
/// loading state, and their next full state save deletes it.
fn migrate_opencode_harness_kind(connection: &Connection) -> Result<()> {
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        for table in ["sessions", "hidden_native_sessions"] {
            let sql: String = transaction.query_row(
                "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1",
                [table],
                |row| row.get(0),
            )?;
            let (_, definition) = sql
                .split_once('(')
                .context("missing harness table definition")?;
            // Later revisions append values after OpenCode, so recognize the
            // value rather than requiring it to remain the final CHECK member.
            if definition.contains("'opencode'") {
                continue;
            }
            ensure!(
                definition.contains("'zcode')"),
                "unexpected {table} harness constraint"
            );
            let definition = definition.replace("'zcode')", "'zcode','opencode')");
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([table], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE {table}_opencode_v74 ({definition};
                 INSERT INTO {table}_opencode_v74 SELECT * FROM {table};
                 DROP TABLE {table};
                 ALTER TABLE {table}_opencode_v74 RENAME TO {table};"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
        }
        ensure!(
            !has_foreign_key_violation_for_tables(
                &transaction,
                &["sessions", "hidden_native_sessions"],
            )?,
            "foreign key violation in OpenCode migration"
        );
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 74
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (74, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 74;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration.context("migrate OpenCode harness constraints")?;
    restored.context("restore foreign key enforcement after OpenCode migration")?;
    Ok(())
}

/// Migration 90: admit `'mimo'` in the harness-kind constraints of `sessions`
/// and `hidden_native_sessions`.
///
/// Breaking: older daemons do not understand the new harness value, and the
/// current load/save model can discard a session they cannot represent. The
/// compatibility floor therefore rises to this revision.
fn migrate_mimo_harness_kind(connection: &Connection) -> Result<()> {
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        for table in ["sessions", "hidden_native_sessions"] {
            let sql: String = transaction.query_row(
                "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1",
                [table],
                |row| row.get(0),
            )?;
            let (_, definition) = sql
                .split_once('(')
                .context("missing harness table definition")?;
            // Later revisions append values after MiMo Code, so recognize the
            // value rather than requiring it to remain the final CHECK member.
            if definition.contains("'mimo'") {
                continue;
            }
            ensure!(
                definition.contains("'opencode')"),
                "unexpected {table} harness constraint"
            );
            let definition = definition.replace("'opencode')", "'opencode','mimo')");
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([table], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE {table}_mimo_v90 ({definition};
                 INSERT INTO {table}_mimo_v90 SELECT * FROM {table};
                 DROP TABLE {table};
                 ALTER TABLE {table}_mimo_v90 RENAME TO {table};"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
        }
        ensure!(
            !has_foreign_key_violation_for_tables(
                &transaction,
                &["sessions", "hidden_native_sessions"],
            )?,
            "foreign key violation in MiMo Code migration"
        );
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 90
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (90, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 90;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration.context("migrate MiMo Code harness constraints")?;
    restored.context("restore foreign key enforcement after MiMo Code migration")?;
    Ok(())
}

/// Admit `added` in the harness-kind constraints of `sessions` and
/// `hidden_native_sessions`, after `previous`, the value the constraint
/// currently ends with, and record `revision` as a breaking migration.
///
/// SQLite cannot alter a CHECK constraint, so each table is rebuilt from its
/// stored definition, keeping every shipped column, index and trigger. A
/// table that already admits `added` is left alone.
fn admit_harness_kind(
    connection: &Connection,
    previous: &str,
    added: &str,
    revision: i64,
) -> Result<()> {
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        for table in ["sessions", "hidden_native_sessions"] {
            let sql: String = transaction.query_row(
                "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1",
                [table],
                |row| row.get(0),
            )?;
            let (_, definition) = sql
                .split_once('(')
                .context("missing harness table definition")?;
            if definition.contains(&format!("'{added}'")) {
                continue;
            }
            let last = format!("'{previous}')");
            ensure!(
                definition.matches(&last).count() == 1,
                "unexpected {table} harness constraint"
            );
            let definition = definition.replace(&last, &format!("'{previous}','{added}')"));
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([table], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE {table}_{added}_v{revision} ({definition};
                 INSERT INTO {table}_{added}_v{revision} SELECT * FROM {table};
                 DROP TABLE {table};
                 ALTER TABLE {table}_{added}_v{revision} RENAME TO {table};"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
        }
        ensure!(
            !has_foreign_key_violation_for_tables(
                &transaction,
                &["sessions", "hidden_native_sessions"],
            )?,
            "foreign key violation while admitting harness {added}"
        );
        transaction.execute_batch(&format!(
            "UPDATE schema_compatibility SET minimum_compatible_version = {revision}
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES ({revision}, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = {revision};"
        ))?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration?;
    restored.context("restore foreign key enforcement after a harness-kind migration")?;
    Ok(())
}

fn remove_harness_constraints(connection: &Connection) -> Result<()> {
    let legacy_alter_table: bool =
        connection.pragma_query_value(None, "legacy_alter_table", |row| row.get(0))?;
    connection.execute_batch("PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        for table in ["sessions", "hidden_native_sessions"] {
            let sql: String = transaction.query_row(
                "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1",
                [table],
                |row| row.get(0),
            )?;
            let (_, definition) = sql
                .split_once('(')
                .context("missing harness table definition")?;
            let Some(start) = definition.find(" CHECK(harness_kind IN (") else {
                continue;
            };
            let end = start
                + definition[start..]
                    .find("))")
                    .context("unterminated harness constraint")?
                + 2;
            let definition = format!("{}{}", &definition[..start], &definition[end..]);
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name=?1
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([table], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE {table}_unconstrained_v126 ({definition};
                 INSERT INTO {table}_unconstrained_v126 SELECT * FROM {table};
                 DROP TABLE {table};
                 ALTER TABLE {table}_unconstrained_v126 RENAME TO {table};"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
        }
        ensure!(
            !has_foreign_key_violation_for_tables(
                &transaction,
                &["sessions", "hidden_native_sessions"],
            )?,
            "foreign key violation while removing harness constraints"
        );
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 126
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (126, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 126;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    let restored_alter = connection.pragma_update(None, "legacy_alter_table", legacy_alter_table);
    migration?;
    restored_alter.context("restore table rename behavior after harness migration")?;
    restored.context("restore foreign key enforcement after a harness-kind migration")?;
    Ok(())
}

// Rebuild from the stored definition so every shipped column and trigger survives.
fn migrate_startup_cleanup_state(connection: &Connection) -> Result<()> {
    const BEFORE: &str = "'stopped','parked','lost',";
    const AFTER: &str = "'stopped','parked','startup-cleanup','lost',";
    connection.execute_batch("PRAGMA foreign_keys = OFF;")?;
    let migration = (|| -> Result<()> {
        let transaction = connection.unchecked_transaction()?;
        let sql: String = transaction.query_row(
            "SELECT sql FROM sqlite_schema WHERE type='table' AND name='sessions'",
            [],
            |row| row.get(0),
        )?;
        let (_, definition) = sql
            .split_once('(')
            .context("missing sessions table definition")?;
        if !definition.contains(AFTER) {
            ensure!(
                definition.matches(BEFORE).count() == 1,
                "unexpected sessions state constraint"
            );
            let definition = definition.replace(BEFORE, AFTER);
            let objects: Vec<String> = transaction
                .prepare(
                    "SELECT sql FROM sqlite_schema WHERE tbl_name='sessions'
                     AND type IN ('index','trigger') AND sql IS NOT NULL",
                )?
                .query_map([], |row| row.get(0))?
                .collect::<rusqlite::Result<_>>()?;
            transaction.execute_batch(&format!(
                "CREATE TABLE sessions_startup_cleanup_v68 ({definition};
                 INSERT INTO sessions_startup_cleanup_v68 SELECT * FROM sessions;
                 DROP TABLE sessions;
                 ALTER TABLE sessions_startup_cleanup_v68 RENAME TO sessions;"
            ))?;
            for object in objects {
                transaction.execute_batch(&object)?;
            }
            ensure!(
                !has_foreign_key_violation_for_tables(&transaction, &["sessions"])?,
                "foreign key violation in the startup-cleanup migration"
            );
        }
        transaction.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version = 68
                 WHERE singleton = 1;
             INSERT INTO schema_migrations(version, applied_at)
                 VALUES (68, strftime('%Y-%m-%dT%H:%M:%fZ','now'));
             PRAGMA user_version = 68;",
        )?;
        transaction.commit()?;
        Ok(())
    })();
    let restored = connection.execute_batch("PRAGMA foreign_keys = ON;");
    migration.context("migrate the sessions state constraint for failed startup cleanup")?;
    restored.context("restore foreign key enforcement after the startup-cleanup migration")?;
    Ok(())
}

pub(super) fn migrate_turn_outcome_schema(connection: &Connection) -> Result<()> {
    let tx = connection.unchecked_transaction()?;
    super::turn_outcome::migrate_turn_outcomes(&tx)?;
    tx.execute_batch(
        "UPDATE schema_compatibility SET minimum_compatible_version = 82 WHERE singleton = 1;
         INSERT INTO schema_migrations(version, applied_at)
             VALUES (82, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
         PRAGMA user_version = 82;",
    )?;
    tx.commit()?;
    Ok(())
}

/// Create an empty store at [`BASELINE_SCHEMA_VERSION`] in one immediate
/// transaction, returning the revision the store now has. The revision is read
/// again under the write lock, so a second process that raced to create the
/// same store finds it already created and reports the version it observes.
fn create_baseline_schema(connection: &Connection) -> Result<i64> {
    connection.execute_batch("BEGIN IMMEDIATE;")?;
    let created = (|| -> Result<i64> {
        let version: i64 = connection.query_row("PRAGMA user_version", [], |row| row.get(0))?;
        if version != 0 {
            return Ok(version);
        }
        connection.execute_batch(include_str!("baseline.sql"))?;
        connection.execute(
            "INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, ?1)",
            [BASELINE_MINIMUM_COMPATIBLE_VERSION],
        )?;
        // Record the revisions the baseline contains, matching the ledger a
        // store that traversed the ladder has. Diagnostics, downgrade fixtures,
        // and the migration tests all read this history.
        connection.execute(
            "WITH RECURSIVE revisions(version) AS (
                 SELECT ?1
                 UNION ALL
                 SELECT version + 1 FROM revisions WHERE version < ?2
             )
             INSERT INTO schema_migrations(version, applied_at)
             SELECT version, strftime('%Y-%m-%dT%H:%M:%fZ', 'now') FROM revisions",
            params![LEGACY_BASELINE_SCHEMA_VERSION, BASELINE_SCHEMA_VERSION],
        )?;
        connection.pragma_update(None, "user_version", BASELINE_SCHEMA_VERSION)?;
        Ok(BASELINE_SCHEMA_VERSION)
    })();
    match created {
        Ok(version) => {
            connection
                .execute_batch("COMMIT;")
                .context("commit baseline database schema")?;
            Ok(version)
        }
        Err(error) => {
            if let Err(rollback) = connection.execute_batch("ROLLBACK;") {
                tracing::warn!(%rollback, "could not roll back a failed baseline schema");
            }
            Err(error.context("create baseline database schema"))
        }
    }
}

/// Create a store at the historical revision-33 baseline. Migration tests use
/// it to replay the shipped ladder from the point that baseline introduced;
/// production code only reaches revision 33 through
/// [`super::legacy_schema::migrate_to_baseline`].
#[cfg(test)]
fn create_legacy_baseline_schema(connection: &Connection) -> Result<()> {
    connection.execute_batch("BEGIN IMMEDIATE;")?;
    let created = (|| -> Result<()> {
        let version: i64 = connection.query_row("PRAGMA user_version", [], |row| row.get(0))?;
        if version != 0 {
            return Ok(());
        }
        connection.execute_batch(include_str!("baseline_v33.sql"))?;
        // Reconstruct the historical revision before traversing its migrations.
        connection.execute_batch(
            "ALTER TABLE sessions ADD COLUMN container_cpus TEXT;
            ALTER TABLE sessions ADD COLUMN container_memory TEXT;",
        )?;
        connection.execute(
            "INSERT INTO schema_compatibility(singleton, minimum_compatible_version) VALUES (1, ?1)",
            [LEGACY_BASELINE_MINIMUM_COMPATIBLE_VERSION],
        )?;
        connection.execute(
            "INSERT INTO schema_migrations(version, applied_at)
             VALUES (?1, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))",
            [LEGACY_BASELINE_SCHEMA_VERSION],
        )?;
        connection.pragma_update(None, "user_version", LEGACY_BASELINE_SCHEMA_VERSION)?;
        Ok(())
    })();
    match created {
        Ok(()) => connection
            .execute_batch("COMMIT;")
            .context("commit legacy baseline database schema"),
        Err(error) => {
            if let Err(rollback) = connection.execute_batch("ROLLBACK;") {
                tracing::warn!(%rollback, "could not roll back a failed legacy baseline schema");
            }
            Err(error.context("create legacy baseline database schema"))
        }
    }
}

#[cfg(test)]
pub(super) fn restore_pre153_transcript_layout(connection: &Connection) {
    if !legacy_schema::table_has_column(
        connection,
        "materialized_transcript_items",
        "detail_offset",
    )
    .unwrap()
    {
        return;
    }

    connection
        .execute_batch(
            "DROP INDEX materialized_transcript_update_ordinal;
         DROP INDEX materialized_transcript_unsettled;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_offset;
         ALTER TABLE materialized_transcript_items DROP COLUMN detail_len;
         ALTER TABLE materialized_transcript_items DROP COLUMN item_kind;
         ALTER TABLE materialized_transcript_items DROP COLUMN settled;
         ALTER TABLE materialized_transcript_items DROP COLUMN update_ordinal;",
        )
        .unwrap();
}

#[cfg(test)]
pub(super) fn advance_test_schema(path: &Path, revision: i64, minimum_compatible: i64) {
    let connection = Connection::open(path).unwrap();
    let transaction = connection.unchecked_transaction().unwrap();
    transaction
        .execute(
            "UPDATE schema_compatibility SET minimum_compatible_version = ?1",
            [minimum_compatible],
        )
        .unwrap();
    transaction
        .execute(
            "INSERT INTO schema_migrations(version, applied_at) VALUES (?1, 'test')",
            [revision],
        )
        .unwrap();
    transaction
        .pragma_update(None, "user_version", revision)
        .unwrap();
    transaction.commit().unwrap();
    forget_verified_schema(path);
}

/// Rewind environment ownership and remove indexes on the columns it added.
#[cfg(test)]
pub(super) fn drop_environment_schema(connection: &Connection) {
    // These historical fixtures also predate removal of the size columns.
    legacy_schema::ensure_session_container_override_columns(connection).unwrap();
    connection
        .execute_batch(
            "DROP INDEX IF EXISTS session_moves_source_environment;
             DROP INDEX IF EXISTS retained_move_sources_environment;",
        )
        .unwrap();
    for (table, column) in [
        ("session_moves", "source_environment_id"),
        ("retained_move_sources", "environment_id"),
    ] {
        if legacy_schema::table_has_column(connection, table, column).unwrap() {
            connection
                .execute_batch(&format!("ALTER TABLE {table} DROP COLUMN {column};"))
                .unwrap();
        }
    }
    connection
        .execute_batch(
            "DROP TRIGGER IF EXISTS environment_report_registered;
        DROP TRIGGER IF EXISTS environment_report_updated;
        DROP TRIGGER IF EXISTS reclaimed_environment_owner_deleted;
        DROP TRIGGER IF EXISTS reclaimed_environment_binding_deleted;
        DROP TABLE IF EXISTS environment_reports;
        DROP TABLE IF EXISTS environment_bindings;
        DROP TABLE IF EXISTS environment_workers;
        DROP TABLE IF EXISTS environments;",
        )
        .unwrap();
}

#[cfg(test)]
pub(super) fn drop_session_row_triggers(connection: &Connection) {
    drop_environment_schema(connection);
    connection
        .execute_batch(
            "DROP TRIGGER IF EXISTS subagent_accounting_kind_insert;
             DROP TRIGGER IF EXISTS subagent_accounting_kind_update;
             DROP TRIGGER IF EXISTS session_rows_deleted;
             DROP TRIGGER IF EXISTS session_rows_destroyed;
             DROP TRIGGER IF EXISTS mailbox_outbox_live_target;
             DROP TRIGGER IF EXISTS github_watch_items_live_creator;
             DROP TRIGGER IF EXISTS github_watch_classifications_live_session;
             DROP TRIGGER IF EXISTS github_watch_classification_failures_live_session;",
        )
        .unwrap();
}

#[cfg(test)]
pub(super) fn restore_github_v166_schema(connection: &Connection) {
    restore_pre188_github_query(connection);
    let exists: bool = connection.query_row("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='github_watch_subscriptions')", [], |row| row.get(0)).unwrap();
    if !exists {
        return;
    }
    connection.execute_batch("DROP TRIGGER IF EXISTS session_rows_deleted;
        DROP TRIGGER IF EXISTS session_rows_destroyed;
        DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
        DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
        ALTER TABLE github_watch_items ADD COLUMN creator_session_id TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_event_key TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_event_json TEXT;
        ALTER TABLE github_watch_items ADD COLUMN lifecycle_at TEXT;
        UPDATE github_watch_items SET creator_session_id=(SELECT session_id FROM github_watch_subscriptions s WHERE s.owner=github_watch_items.owner AND s.repo=github_watch_items.repo AND s.number=github_watch_items.number AND s.role='creator' LIMIT 1);
        DROP TABLE github_watch_subscriptions;
        DROP TABLE github_watch_self_actions;
        DROP TABLE github_watch_tool_cursors;
        CREATE TABLE github_watch_classifications(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,kind TEXT NOT NULL,title TEXT NOT NULL,url TEXT NOT NULL,created_at TEXT NOT NULL,interested INTEGER NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;
        CREATE TABLE github_watch_classification_failures(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,attempts INTEGER NOT NULL,last_attempt_at_ms INTEGER NOT NULL,next_attempt_at_ms INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;").unwrap();
}

#[cfg(test)]
pub(super) fn restore_github_v84_schema(connection: &Connection) {
    restore_github_v166_schema(connection);
    drop_session_row_triggers(connection);
    if !legacy_schema::table_has_column(connection, "github_watch_items", "timeline_at").unwrap() {
        return;
    }
    connection.execute_batch(
            "DROP TRIGGER IF EXISTS github_watch_subscriptions_live_session;
             DROP TRIGGER IF EXISTS github_watch_self_actions_live_session;
             DROP TABLE IF EXISTS github_watch_subscriptions;
             DROP TABLE IF EXISTS github_watch_self_actions;
             DROP TABLE IF EXISTS github_watch_tool_cursors;
             CREATE TABLE IF NOT EXISTS github_watch_classifications(owner TEXT NOT NULL,repo TEXT NOT NULL,number INTEGER NOT NULL,session_id TEXT NOT NULL,kind TEXT NOT NULL,title TEXT NOT NULL,url TEXT NOT NULL,created_at TEXT NOT NULL,interested INTEGER NOT NULL,created INTEGER NOT NULL,PRIMARY KEY(owner,repo,number,session_id)) STRICT;
             DROP TABLE IF EXISTS github_watch_classification_failures;
             DROP TABLE IF EXISTS github_seen_items;
             ALTER TABLE github_watch_cursors RENAME TO github_watch_cursors_new;
             CREATE TABLE github_watch_cursors (owner TEXT NOT NULL, repo TEXT NOT NULL,
                items_watermark_at TEXT, items_watermark_id INTEGER, items_etag TEXT, comments_cursor TEXT,
                PRIMARY KEY(owner, repo)) STRICT;
             INSERT INTO github_watch_cursors(owner, repo) SELECT owner, repo FROM github_watch_cursors_new;
             DROP TABLE github_watch_cursors_new;
             ALTER TABLE github_watch_items DROP COLUMN timeline_at;
             ALTER TABLE github_watch_items DROP COLUMN timeline_id;
             ALTER TABLE github_watch_items DROP COLUMN review_comments_at;
             ALTER TABLE github_watch_items DROP COLUMN review_comments_id;
             ALTER TABLE github_watch_items DROP COLUMN processed_at;
             ALTER TABLE github_watch_items ADD COLUMN pull_request_etag TEXT;
             ALTER TABLE github_watch_items ADD COLUMN pull_request_state TEXT;"
        ).unwrap();
}

/// Rewinds revision 145 in a current-schema database: the single `active`
/// and `active_group` columns and a single `push_findings` object return, and
/// `open_reviews` goes, so a historical fixture has the shape older builds
/// wrote. Does nothing to a store that already has that shape.
#[cfg(test)]
pub(super) fn restore_pre145_review_columns(connection: &Connection) {
    if !legacy_schema::table_has_column(connection, "turn_review_state", "open_reviews").unwrap() {
        return;
    }
    connection
        .execute_batch(
            "ALTER TABLE turn_review_state ADD COLUMN active TEXT;
             ALTER TABLE turn_review_state ADD COLUMN active_group TEXT;
             UPDATE turn_review_state SET
                 active = json_extract(open_reviews, '$[0].active'),
                 active_group = json_extract(open_reviews, '$[0].group');
             UPDATE turn_review_state SET push_findings = json_extract(push_findings, '$[0]')
                 WHERE push_findings IS NOT NULL;
             ALTER TABLE turn_review_state DROP COLUMN open_reviews;",
        )
        .unwrap();
}

/// Rewinds revision 188 in a current-schema database: the query subscription
/// table and the widened session triggers.
/// Does nothing to a store that already has that shape.
#[cfg(test)]
pub(super) fn restore_pre188_github_query(connection: &Connection) {
    let table_exists = |name: &str| -> bool {
        connection
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?1)",
                [name],
                |row| row.get(0),
            )
            .unwrap()
    };
    if !table_exists("github_query_subscriptions") {
        return;
    }
    connection
        .execute_batch(
            "DROP TRIGGER IF EXISTS session_rows_deleted;
             DROP TRIGGER IF EXISTS session_rows_destroyed;
             DROP TABLE github_query_subscriptions;
             DROP TABLE IF EXISTS github_query_cancellations;
             DROP TABLE IF EXISTS github_query_requests;",
        )
        .unwrap();
    if table_exists("github_watch_subscriptions") {
        connection
            .execute_batch(&format!(
                "CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN {} END;
                 CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions WHEN NEW.state = 'destroyed-with-data-loss' BEGIN {} END;",
                gone_session_rows_v167_sql("OLD"),
                gone_session_rows_v167_sql("NEW")
            ))
            .unwrap();
    }
}

#[cfg(test)]
pub(super) fn restore_pre186_close_kind(connection: &Connection) {
    restore_pre188_github_query(connection);
    if legacy_schema::table_has_column(connection, "sessions", "close_kind").unwrap() {
        connection
            .execute_batch("ALTER TABLE sessions DROP COLUMN close_kind;")
            .unwrap();
    }
}

/// Rewinds the revision 185 and 186 columns for historical fixtures.
/// Does nothing to a store that already has that shape.
#[cfg(test)]
pub(super) fn restore_pre185_materialized_sessions(connection: &Connection) {
    restore_pre186_close_kind(connection);
    if !legacy_schema::table_has_column(
        connection,
        "materialized_sessions",
        "last_command_result_json",
    )
    .unwrap()
    {
        return;
    }
    connection
        .execute_batch(
            "DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE;
             ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json;",
        )
        .unwrap();
}

/// Rewinds the preference table in a current-schema database so an ad-hoc
/// historical fixture has the singleton shape that existed before revision 101.
#[cfg(test)]
pub(super) fn restore_pre101_subagent_preference(connection: &Connection) {
    if !legacy_schema::table_has_column(connection, "subagent_preference", "profile_id").unwrap() {
        return;
    }
    connection
        .execute_batch(
            "ALTER TABLE subagent_preference RENAME TO subagent_preference_profiled;
             CREATE TABLE subagent_preference (singleton INTEGER PRIMARY KEY CHECK(singleton = 1), policy TEXT NOT NULL CHECK(json_valid(policy)));
             INSERT INTO subagent_preference(singleton, policy)
                 SELECT 1, policy FROM subagent_preference_profiled WHERE profile_id='';
             DROP TABLE subagent_preference_profiled;",
        )
        .unwrap();
}

/// Historical fixtures must remove review columns introduced afterward.
#[cfg(test)]
pub(super) fn restore_review_state_schema(connection: &Connection, version: i64) {
    if version < 145 {
        restore_pre145_review_columns(connection);
    }
    // Rewinding the ledger must also restore the constraint removed by 126,
    // otherwise historical harness-admission migrations see a modern table.
    if version < 126 {
        connection.execute_batch("PRAGMA writable_schema=ON;
            UPDATE sqlite_schema SET sql=replace(sql, 'harness_kind TEXT NOT NULL',
                'harness_kind TEXT NOT NULL CHECK(harness_kind IN (''codex'',''claude'',''kimi'',''grok'',''deepseek'',''muse'',''opencode'',''mimo'',''dsh''))')
            WHERE name IN ('sessions','hidden_native_sessions') AND sql NOT LIKE '%CHECK(harness_kind IN (%';
            PRAGMA writable_schema=RESET;").unwrap();
    }

    if version < 122 {
        drop_environment_schema(connection);
    }
    if version < 121 {
        drop_session_row_triggers(connection);
    }
    if version < 119
        && legacy_schema::table_has_column(connection, "sessions", "no_github_credentials").unwrap()
    {
        connection
            .execute_batch("ALTER TABLE sessions DROP COLUMN no_github_credentials;")
            .unwrap();
    }
    restore_pre116_prompt_history(connection, version);
    if version < 114
        && legacy_schema::table_has_column(connection, "turn_review_state", "declined_findings")
            .unwrap()
    {
        connection
            .execute_batch("ALTER TABLE turn_review_state DROP COLUMN declined_findings;")
            .unwrap();
    }
    if version < 109 {
        for column in ["pending_followup", "forward_attempts"] {
            if legacy_schema::table_has_column(connection, "turn_review_state", column).unwrap() {
                connection
                    .execute_batch(&format!(
                        "ALTER TABLE turn_review_state DROP COLUMN {column};"
                    ))
                    .unwrap();
            }
        }
    }
    if version < 106
        && legacy_schema::table_has_column(connection, "turn_review_state", "active_group").unwrap()
    {
        connection
            .execute_batch("ALTER TABLE turn_review_state DROP COLUMN active_group;")
            .unwrap();
    }
    if version < 104
        && legacy_schema::table_has_column(connection, "turn_review_state", "push_findings")
            .unwrap()
    {
        connection
            .execute_batch("ALTER TABLE turn_review_state DROP COLUMN push_findings;")
            .unwrap();
    }
}

/// Historical fixtures must remove revision 116's prompt-history triggers and
/// index. Revision 77 recreates `prompt_history`, and SQLite refuses that
/// rename while triggers on other tables still name the dropped table.
#[cfg(test)]
pub(super) fn restore_pre116_prompt_history(connection: &Connection, version: i64) {
    if version < 116 {
        connection
            .execute_batch(
                "DROP TRIGGER IF EXISTS prompt_history_top_level_only;
                 DROP TRIGGER IF EXISTS prompt_history_child_registered;
                 DROP TRIGGER IF EXISTS prompt_history_session_destroyed;
                 DROP TRIGGER IF EXISTS prompt_history_text_insert;
                 DROP TRIGGER IF EXISTS prompt_history_text_delete;
                 DROP TRIGGER IF EXISTS prompt_history_text_update;
                 DROP TABLE IF EXISTS prompt_history_text;
                 DROP INDEX IF EXISTS prompt_history_command;",
            )
            .unwrap();
        if legacy_schema::table_has_column(connection, "prompt_history", "command_id").unwrap() {
            connection
                .execute_batch("ALTER TABLE prompt_history DROP COLUMN command_id;")
                .unwrap();
        }
    }
}

#[cfg(test)]
mod reader_tests {
    use super::*;

    #[test]
    fn schema_152_folds_only_mjolnir_policies_and_fences_revision_151() {
        use mj_core::subagent::SubagentPolicy;

        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("orchestrator-policies.sqlite");
        drop(open_writer(&path).unwrap());
        stamp_schema_version(&path, 151);
        let mut connection = Connection::open(&path).unwrap();
        // This fixture saves sessions with current code, which writes the
        // placement column revision 161 adds. Revision 152 never reaches 161.
        for table in ["session_targets", "environment_workers"] {
            connection
                .execute_batch(&format!("ALTER TABLE {table} ADD COLUMN machine_id TEXT; ALTER TABLE {table} ADD COLUMN data_root BLOB;"))
                .unwrap();
        }
        let mjolnir = serde_json::json!({
            "mode": "mjolnir",
            "subtle": { "model": "preserved", "effort": "high" }
        });
        let transaction = connection.transaction().unwrap();
        // The current session writer references the later close-kind column.
        transaction
            .execute_batch("ALTER TABLE sessions ADD COLUMN close_kind TEXT;")
            .unwrap();
        for (id, policy, enabled) in [
            ("mjolnir", Some(mjolnir.clone()), true),
            ("disabled", Some(mjolnir.clone()), false),
            ("native", Some(serde_json::json!({"mode": "native"})), true),
            ("none", Some(serde_json::json!({"mode": "none"})), true),
            ("absent", None, true),
        ] {
            let session = super::super::tests::session(id, "project");
            state_io::insert_session(
                &transaction,
                &session,
                &crate::database::state_io::configured_sessions_root(),
            )
            .unwrap();
            transaction
                .execute(
                    "UPDATE sessions SET subagents = ?2, supervisors = ?3 WHERE session_id = ?1",
                    params![id, policy.as_ref().map(ToString::to_string), enabled],
                )
                .unwrap();
            transaction
                .execute(
                    "INSERT INTO supervisor_preference(profile_id, enabled) VALUES (?1, ?2)",
                    params![id, enabled],
                )
                .unwrap();
            if let Some(json) = policy {
                transaction
                    .execute(
                        "INSERT INTO subagent_preference(profile_id, policy) VALUES (?1, ?2)",
                        params![id, json.to_string()],
                    )
                    .unwrap();
            }
        }
        transaction
            .execute_batch("ALTER TABLE sessions DROP COLUMN close_kind;")
            .unwrap();
        transaction
            .execute_batch(
                "CREATE TRIGGER interrupt_152 BEFORE INSERT ON schema_migrations WHEN NEW.version=152
             BEGIN SELECT RAISE(ABORT, 'fixture interruption'); END;
             CREATE TRIGGER stop_at_152 BEFORE INSERT ON schema_migrations WHEN NEW.version > 152
             BEGIN SELECT RAISE(ABORT, 'fixture revision 152 boundary'); END;",
            )
            .unwrap();
        transaction.commit().unwrap();

        assert!(migrate_schema(&connection, None).is_err());
        let before = read_schema_state(&connection).unwrap();
        assert_eq!(
            (before.revision, before.minimum_compatible),
            (151, Some(151))
        );
        let previous = state_io::load_state_with(
            &connection,
            &crate::database::state_io::configured_sessions_root(),
        )
        .unwrap();
        assert!(matches!(
            previous.sessions["mjolnir"].subagents,
            Some(SubagentPolicy::Mjolnir {
                orchestrators: false,
                ..
            })
        ));
        connection
            .execute_batch("DROP TRIGGER interrupt_152")
            .unwrap();
        let error = migrate_schema(&connection, None).unwrap_err();
        assert!(error.to_string().contains("fixture revision 152 boundary"));

        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(
            (schema.revision, schema.minimum_compatible),
            (152, Some(152))
        );
        assert!(schema.ensure_supported_by(151).is_err());
        let state = state_io::load_state_with(
            &connection,
            &crate::database::state_io::configured_sessions_root(),
        )
        .unwrap();
        let migrated = state.sessions["mjolnir"].subagents.as_ref().unwrap();
        assert!(matches!(
            migrated,
            SubagentPolicy::Mjolnir {
                orchestrators: true,
                ..
            }
        ));
        assert_eq!(
            migrated
                .override_choice(mj_core::subagent::SubagentTaskType::Subtle)
                .unwrap()
                .model,
            "preserved"
        );
        assert_eq!(&state.last_subagent_policies["mjolnir"], migrated);
        for id in ["native", "none", "disabled", "absent"] {
            assert_eq!(
                state.sessions[id].subagents,
                previous.sessions[id].subagents
            );
            assert_eq!(
                state.last_subagent_policies.get(id),
                previous.last_subagent_policies.get(id)
            );
        }
    }

    // Hard-won: unknown harness rows were erased by full snapshot saves.
    #[test]
    fn unknown_harness_survives_migration_and_snapshot_save() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("future.sqlite3");
        let connection = Connection::open(&path).unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection.execute_batch("CREATE TRIGGER stop_harness BEFORE INSERT ON schema_migrations WHEN NEW.version > 125 BEGIN SELECT RAISE(ABORT, 'boundary'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection.execute_batch("DROP TRIGGER stop_harness;
        INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
        INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at) VALUES ('kept','kept','codex','codex','target','stopped','now');
        CREATE INDEX harness_fixture_index ON sessions(title);
        CREATE TRIGGER harness_external_trigger AFTER UPDATE ON session_contexts BEGIN SELECT count(*) FROM sessions; END;
        CREATE TRIGGER harness_fixture_trigger AFTER UPDATE OF title ON sessions BEGIN SELECT 1; END;").unwrap();
        migrate_schema(&connection, None).unwrap();
        connection.execute_batch("UPDATE sessions SET harness_kind='future-harness'; INSERT INTO hidden_native_sessions VALUES ('future-harness','native','now');").unwrap();
        let snapshot = || {
            let mut query = connection
                .prepare("SELECT * FROM sessions WHERE session_id='kept'")
                .unwrap();
            let columns = query.column_count();
            query
                .query_row([], |row| {
                    (0..columns)
                        .map(|i| row.get::<_, rusqlite::types::Value>(i))
                        .collect::<rusqlite::Result<Vec<_>>>()
                })
                .unwrap()
        };
        let before = snapshot();
        let state = load_state_from(&path).unwrap();
        assert!(!state.sessions.contains_key("kept"));
        save_state_to(&path, &state).unwrap();
        assert_eq!(before, snapshot());
        assert_eq!(
            connection
                .query_row(
                    "SELECT harness_kind FROM sessions WHERE session_id='kept'",
                    [],
                    |r| r.get::<_, String>(0)
                )
                .unwrap(),
            "future-harness"
        );
        assert_eq!(
        connection
            .query_row(
                "SELECT count(*) FROM hidden_native_sessions WHERE harness_kind='future-harness'",
                [],
                |r| r.get::<_, i64>(0)
            )
            .unwrap(),
        1
    );
        assert_eq!(connection.query_row("SELECT count(*) FROM sqlite_schema WHERE name IN ('harness_fixture_index','harness_fixture_trigger')", [], |r| r.get::<_, i64>(0)).unwrap(), 2);
        assert!(
            !connection
                .prepare("PRAGMA foreign_key_check")
                .unwrap()
                .exists([])
                .unwrap()
        );
    }

    #[test]
    fn terminal_draft_migration_preserves_archives_and_admits_tombstones() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        let connection = Connection::open(&path).unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection
            .execute_batch(
                "CREATE TRIGGER stop_before_terminal_drafts BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 122 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;",
            )
            .unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        assert_eq!(
            connection
                .query_row("PRAGMA user_version", [], |row| row.get::<_, i64>(0))
                .unwrap(),
            122
        );
        connection
            .execute_batch(
                "DROP TRIGGER stop_before_terminal_drafts;
                 INSERT INTO workspaces(workspace_id,name,name_key,created_at,last_opened_at)
                     VALUES ('workspace','Workspace','workspace','now','now');
                 INSERT INTO session_contexts(session_id,bundle_id,created_at,workspace_id)
                     VALUES ('session','project','now','workspace');
                 INSERT INTO detached_drafts(
                     draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,recovered_at
                 ) VALUES ('archive','workspace','session','terminal',123,'then','old archive','recovered');",
            )
            .unwrap();

        migrate_schema(&connection, None).unwrap();

        let archive: (String, i64, String, Option<i64>) = connection
            .query_row(
                "SELECT text, owner_pid, recovered_at, revision FROM detached_drafts
                  WHERE draft_id='archive'",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
            )
            .unwrap();
        assert_eq!(
            archive,
            ("old archive".into(), 123, "recovered".into(), None)
        );
        connection
            .execute(
                "INSERT INTO detached_drafts(
                     draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,revision
                 ) VALUES ('tombstone','workspace','session','terminal',123,'now','',1)",
                [],
            )
            .unwrap();
        let foreign_key_errors: i64 = connection
            .query_row("SELECT count(*) FROM pragma_foreign_key_check", [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(foreign_key_errors, 0);
    }

    #[test]
    fn memory_key_sidecar_upgrades_163_and_raises_compatibility_floor() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        save_session_to(&path, &super::super::tests::session("kept", "project")).unwrap();
        stamp_schema_version(&path, 163);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(163).is_err());
        state.ensure_supported_by(SCHEMA_VERSION).unwrap();
        super::super::pin_session_memory_key_with(&connection, "kept", "pinned").unwrap();
        assert_eq!(
            super::super::read_pinned_memory_key_with(&connection, "kept")
                .unwrap()
                .as_deref(),
            Some("pinned")
        );
        connection
            .execute(
                "UPDATE sessions SET title='old writer' WHERE session_id='kept'",
                [],
            )
            .unwrap();
        assert_eq!(
            super::super::read_pinned_memory_key_with(&connection, "kept")
                .unwrap()
                .as_deref(),
            Some("pinned")
        );
        connection
            .execute("DELETE FROM sessions WHERE session_id='kept'", [])
            .unwrap();
        assert_eq!(
            super::super::read_pinned_memory_key_with(&connection, "kept").unwrap(),
            None
        );
    }

    #[test]
    fn role_assignment_migration_166_preserves_165_compatibility() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        save_session_to(&path, &super::super::tests::session("kept", "project")).unwrap();
        stamp_schema_version(&path, 165);
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch("DROP TABLE role_assignment_state; DROP TABLE role_assignment_changes;")
            .unwrap();
        connection.execute_batch("CREATE TRIGGER stop_before_167 BEFORE INSERT ON schema_migrations WHEN NEW.version=167 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;").unwrap();
        assert!(
            migrate_schema(&connection, None)
                .unwrap_err()
                .to_string()
                .contains("fixture boundary")
        );
        connection
            .execute_batch("DROP TRIGGER stop_before_167;")
            .unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, 166);
        assert_eq!(state.minimum_compatible, Some(165));
        state.ensure_supported_by(165).unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(164).is_err());
        state.ensure_supported_by(SCHEMA_VERSION).unwrap();
        connection
            .execute("INSERT INTO role_assignment_state VALUES (1, '{}', 1)", [])
            .unwrap();
        let count: i64 = connection
            .query_row(
                "SELECT count(*) FROM sessions WHERE session_id='kept'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(count, 1);
    }

    #[test]
    fn report_trigger_removal_at_165_raises_the_compatibility_floor() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        save_session_to(&path, &super::super::tests::session("kept", "project")).unwrap();
        stamp_schema_version(&path, 164);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        let report_triggers = |connection: &Connection| {
            connection
                .query_row(
                    "SELECT count(*) FROM sqlite_schema
                      WHERE type='trigger' AND name IN
                            ('environment_report_registered','environment_report_updated')",
                    [],
                    |row| row.get::<_, i64>(0),
                )
                .unwrap()
        };
        assert_eq!(
            report_triggers(&connection),
            2,
            "a 164 store mirrors report directories with triggers"
        );
        migrate_schema(&connection, None).unwrap();
        assert_eq!(
            report_triggers(&connection),
            0,
            "the report-dir writer owns the environment ledger"
        );
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(164).is_err());
        state.ensure_supported_by(SCHEMA_VERSION).unwrap();
    }

    #[test]
    fn host_bare_migration_preserves_leases_and_rejects_invalid_rows() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("PRAGMA foreign_keys=ON;").unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection.execute_batch("CREATE TRIGGER stop_before_163 BEFORE INSERT ON schema_migrations WHEN NEW.version=163 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        assert_eq!(read_schema_state(&connection).unwrap().revision, 162);
        for table in ["session_targets", "environment_workers"] {
            assert!(!legacy_schema::table_has_column(&connection, table, "data_root").unwrap());
            let sql: String = connection
                .query_row(
                    "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?1",
                    [table],
                    |row| row.get(0),
                )
                .unwrap();
            assert!(sql.contains("CHECK(kind IN"), "{sql}");
        }
        assert_eq!(
            connection
                .query_row("PRAGMA foreign_keys", [], |row| row.get::<_, i64>(0))
                .unwrap(),
            1
        );
        connection.execute_batch("DROP TRIGGER stop_before_163;
            INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old','project','now'),('new','project','now');
            INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at) VALUES ('old','old','codex','codex','target','stopped','now'),('new','new','codex','codex','target','stopped','now');
            INSERT INTO session_targets(session_id,kind,workspace) VALUES ('old','local-bare',X'2F746D702F6F6C64');
            INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('environment','old','active','{}');
            INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id) VALUES ('lease','environment','old','local-bare',X'2F746D702F6F6C64','target');
            UPDATE environments SET target_lease_id='lease' WHERE environment_id='environment';").unwrap();
        migrate_schema(&connection, None).unwrap();
        assert_eq!(
            read_schema_state(&connection).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
        assert_eq!(
            connection
                .query_row("PRAGMA foreign_keys", [], |row| row.get::<_, i64>(0))
                .unwrap(),
            1
        );
        assert!(
            !has_foreign_key_violation_for_tables(
                &connection,
                &["session_targets", "environment_workers", "environments"]
            )
            .unwrap()
        );
        assert_eq!(
            connection
                .query_row(
                    "SELECT target_lease_id FROM environments WHERE environment_id='environment'",
                    [],
                    |row| row.get::<_, String>(0)
                )
                .unwrap(),
            "lease"
        );
        for index in [
            "environment_worker_identity",
            "environment_workers_environment",
        ] {
            assert_eq!(
                connection
                    .query_row(
                        "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name=?1",
                        [index],
                        |row| row.get::<_, i64>(0)
                    )
                    .unwrap(),
                1
            );
        }
        let columns = connection
            .prepare("PRAGMA index_info(environment_workers_environment)")
            .unwrap()
            .query_map([], |row| row.get::<_, String>(2))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(columns, ["environment_id", "worker_session_id", "lease_id"]);
        let table_columns = connection
            .prepare("PRAGMA table_info(environment_workers)")
            .unwrap()
            .query_map([], |row| row.get::<_, String>(1))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(
            table_columns.last().map(String::as_str),
            Some("runtime_json")
        );
        let target = mj_core::state::TargetLocator::SshHostBare {
            host: "source".into(),
            data_root: "/old".into(),
        };
        let tx = connection.unchecked_transaction().unwrap();
        let invalid = mj_core::state::TargetLocator::SshHostBare {
            host: "source".into(),
            data_root: "/".into(),
        };
        assert!(super::super::state_io::insert_target(&tx, "new", &invalid, None).is_err());
        super::super::state_io::insert_target(&tx, "new", &target, None).unwrap();
        let f = super::super::state_io::stored_target_values(&target).unwrap();
        tx.execute("INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,target_template_id,kind,host,data_root) VALUES ('new-lease','environment','new','target',?1,?2,?3)", rusqlite::params![f.kind,f.host,f.data_root]).unwrap();
        tx.commit().unwrap();
        assert_eq!(
            super::super::state_io::read_targets(&connection, Some("new")).unwrap()["new"],
            target
        );
        let loaded = connection.query_row("SELECT kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,data_root FROM environment_workers WHERE lease_id='new-lease'", [], |row| super::super::state_io::decode_target(row,0,"new")).unwrap();
        assert_eq!(loaded, target);
        for sql in [
            "UPDATE session_targets SET kind='unknown' WHERE session_id='new'",
            "UPDATE session_targets SET kind='ssh-host-bare',data_root=NULL WHERE session_id='new'",
            "UPDATE session_targets SET data_root=X'2f6f6c64',resource_id='unexpected' WHERE session_id='new'",
        ] {
            connection.execute(sql, []).unwrap();
            let error = super::super::state_io::read_targets(&connection, Some("new")).unwrap_err();
            assert!(format!("{error:#}").contains("new"));
        }
    }

    #[test]
    fn nitro_target_kind_migration_keeps_rows_admits_the_kind_and_raises_the_floor() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        let connection = Connection::open(&path).unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection
            .execute_batch(
                "CREATE TRIGGER stop_before_nitro BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 123 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;",
            )
            .unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        let released = read_schema_state(&connection).unwrap();
        assert_eq!(released.revision, 123);
        assert_eq!(released.minimum_compatible, Some(123));
        for id in ["apple", "nitro", "no-host"] {
            connection
                .execute_batch(&format!(
                    "INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('{id}','project','now');
                     INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                         VALUES ('{id}','{id}','codex','codex','target','stopped','now');"
                ))
                .unwrap();
        }
        // The revision-123 table refuses the new kind, which is what keeps an
        // older daemon from storing a row it could not read back.
        let insert_nitro = "INSERT INTO session_targets(session_id, kind, host, resource_id)
                            VALUES ('nitro', 'ssh-nitro', 'ec2.example.test', 'mj-nitro')";
        assert!(connection.execute(insert_nitro, []).is_err());
        connection
            .execute_batch(
                "DROP TRIGGER stop_before_nitro;
                 INSERT INTO session_targets(session_id, kind, host, resource_id, borrowed_from)
                     VALUES ('apple', 'ssh-apple-container', 'mac.example.test', 'mj-apple', 'parent');
                 INSERT INTO environments(environment_id, owner_session_id, phase, placement_json)
                     VALUES ('environment', 'apple', 'active', '{}');
                 INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, target_template_id)
                     VALUES ('lease', 'environment', 'apple', 'ssh-apple-container', 'mac.example.test', 'mj-apple', 'target');
                 UPDATE environments SET target_lease_id = 'lease' WHERE environment_id = 'environment';",
            )
            .unwrap();

        migrate_schema(&connection, None).unwrap();

        let kept: (String, String, String, Option<String>) = connection
            .query_row(
                "SELECT kind, host, resource_id, borrowed_from FROM session_targets
                  WHERE session_id='apple'",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
            )
            .unwrap();
        assert_eq!(
            kept,
            (
                "ssh-apple-container".into(),
                "mac.example.test".into(),
                "mj-apple".into(),
                Some("parent".into())
            )
        );
        connection.execute(insert_nitro, []).unwrap();
        // The physical ownership ledger admits the kind too, and rebuilding
        // its table did not clear the lease that points at it (the foreign
        // key is `ON DELETE SET NULL`).
        let lease: Option<String> = connection
            .query_row(
                "SELECT target_lease_id FROM environments WHERE environment_id = 'environment'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(lease.as_deref(), Some("lease"));
        connection
            .execute(
                "INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, target_template_id)
                 VALUES ('nitro-lease', 'environment', 'nitro', 'ssh-nitro', 'ec2.example.test', 'mj-nitro', 'target')",
                [],
            )
            .unwrap();
        // Revision 163 moves kind-shape validation into the Rust reader.
        connection.execute("INSERT INTO session_targets(session_id, kind, resource_id) VALUES ('no-host', 'ssh-nitro', 'mj-nitro')", []).unwrap();
        assert!(super::super::state_io::read_targets(&connection, Some("no-host")).is_err());
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(123).is_err());
    }

    #[test]
    fn removed_plan_review_tables_raise_the_floor_and_preserve_turn_reviews() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("upgrade.sqlite3");
        let connection = Connection::open(&path).unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection
            .execute_batch(
                "CREATE TRIGGER stop_before_removal BEFORE INSERT ON schema_migrations
             WHEN NEW.version > 94 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;",
            )
            .unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        let released = read_schema_state(&connection).unwrap();
        assert_eq!(released.revision, 94);
        assert_eq!(released.minimum_compatible, Some(92));
        connection.execute_batch(
            "DROP TRIGGER stop_before_removal;
             INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','local','error','now');
             INSERT INTO turn_review_state(session_id,baselines,reviewed_through_ordinal)
                 VALUES ('kept','{\"/repo\":\"tree\"}',42);",
        ).unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert!(
            state
                .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION - 1)
                .is_err()
        );
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let revisions = connection
            .prepare("SELECT version FROM schema_migrations WHERE version >= 93 ORDER BY version")
            .unwrap()
            .query_map([], |row| row.get::<_, i64>(0))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(revisions, (93..=SCHEMA_VERSION).collect::<Vec<_>>());
        let fresh = Connection::open_in_memory().unwrap();
        migrate_schema(&fresh, None).unwrap();
        let schema = |database: &Connection| {
            database
                .prepare("SELECT name, sql FROM sqlite_schema WHERE type='table' ORDER BY name")
                .unwrap()
                .query_map([], |row| {
                    Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
                })
                .unwrap()
                .collect::<rusqlite::Result<Vec<_>>>()
                .unwrap()
        };
        assert_eq!(schema(&connection), schema(&fresh));
        assert!(state.ensure_supported_by(94).is_err());
        assert!(state.ensure_supported_by(92).is_err());
        // Both legacy tables have been removed, while the independent turn-review state remains.
        let tables: Vec<String> = connection
            .prepare("SELECT name FROM sqlite_schema WHERE type='table'")
            .unwrap()
            .query_map([], |row| row.get(0))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert!(!tables.iter().any(|name| name.starts_with("second_")));
        let retained: (String, i64) = connection.query_row(
            "SELECT baselines,reviewed_through_ordinal FROM turn_review_state WHERE session_id='kept'", [],
            |row| Ok((row.get(0)?,row.get(1)?)),
        ).unwrap();
        assert_eq!(retained, ("{\"/repo\":\"tree\"}".into(), 42));
    }

    #[test]
    fn restart_intent_schema_matches_for_fresh_and_upgraded_stores() {
        let directory = tempfile::tempdir().unwrap();
        let fresh = Connection::open(directory.path().join("fresh.sqlite3")).unwrap();
        migrate_schema(&fresh, None).unwrap();

        let upgraded = Connection::open(directory.path().join("upgraded.sqlite3")).unwrap();
        create_legacy_baseline_schema(&upgraded).unwrap();
        upgraded
            .execute_batch(
                "CREATE TRIGGER stop_before_restart_migration BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > 82
                 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;",
            )
            .unwrap();
        assert!(migrate_schema(&upgraded, None).is_err());
        if !upgraded.is_autocommit() {
            upgraded.execute_batch("ROLLBACK").unwrap();
        }
        upgraded.execute_batch(
            "INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','podman','closing','now');
             INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at,checkpoint_sha256,checkpoint_started)
                 VALUES ('kept','restart-kept','stopping','now','sealed-sha',1);"
        ).unwrap();
        assert!(migrate_schema(&upgraded, None).is_err());
        if !upgraded.is_autocommit() {
            upgraded.execute_batch("ROLLBACK").unwrap();
        }
        let retained: (String, String) = upgraded.query_row(
            "SELECT operation_id,checkpoint_sha256 FROM session_restart_intents WHERE session_id='kept'",
            [], |row| Ok((row.get(0)?,row.get(1)?)),
        ).unwrap();
        assert_eq!(retained, ("restart-kept".into(), "sealed-sha".into()));
        upgraded
            .execute_batch("DROP TRIGGER stop_before_restart_migration")
            .unwrap();
        assert_eq!(read_schema_state(&upgraded).unwrap().revision, 82);
        assert!(migrate_schema(&upgraded, None).is_ok());

        let upgraded_schema = read_schema_state(&upgraded).unwrap();
        assert_eq!(
            upgraded_schema.minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
        assert!(upgraded_schema.ensure_supported_by(82).is_err());
        upgraded.execute("UPDATE session_restart_intents SET phase='recreating_container' WHERE session_id='kept'", []).unwrap();
        let retained: (String, String, bool) = upgraded.query_row(
            "SELECT operation_id,checkpoint_sha256,checkpoint_started FROM session_restart_intents WHERE session_id='kept'",
            [], |row| Ok((row.get(0)?,row.get(1)?,row.get(2)?)),
        ).unwrap();
        assert_eq!(retained, ("restart-kept".into(), "sealed-sha".into(), true));

        let table_sql = |connection: &Connection| {
            connection
                .query_row(
                    "SELECT sql FROM sqlite_schema WHERE type='table' AND name='session_restart_intents'",
                    [],
                    |row| row.get::<_, String>(0),
                )
                .unwrap()
        };
        assert_eq!(table_sql(&fresh), table_sql(&upgraded));
        assert_eq!(read_schema_state(&fresh).unwrap().revision, SCHEMA_VERSION);
        assert_eq!(
            read_schema_state(&upgraded).unwrap().revision,
            SCHEMA_VERSION
        );
    }

    // Hard-won: 0d648876: web New saved generated placeholders as manual overrides.
    #[test]
    fn default_title_override_repair_runs_once_and_preserves_manual_names() {
        let connection = Connection::open_in_memory().unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection.execute_batch("CREATE TRIGGER stop_repair BEFORE INSERT ON schema_migrations WHEN NEW.version=112 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        connection
            .execute_batch("DROP TRIGGER stop_repair;")
            .unwrap();
        for (id, title, manual, directory) in [
            (
                "project",
                "repo via fake",
                "repo via fake",
                Some(Path::new("/work/repo/.mj/clones/session-id/")),
            ),
            ("bundle", "bundle via fake", "bundle via fake", None),
            ("rename", "bundle via fake", "My manual name", None),
            ("custom", "Fix the parser", "Fix the parser", None),
            ("moved", "bundle via original", "bundle via original", None),
            ("words", "a b via c", "a b via c", None),
            ("repeated", "a via b via c", "a via b via c", None),
            ("unicode", "a via b\u{2003}c", "a via b\u{2003}c", None),
            ("empty", "a via ", "a via ", None),
            ("child", "bundle via fake", "bundle via fake", None),
        ] {
            connection.execute("INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES (?1,'bundle','now')", [id]).unwrap();
            connection.execute("INSERT INTO sessions(session_id,title,session_title_override,harness_kind,last_profile,target_template_id,state,updated_at,project_directory) VALUES (?1,?2,?3,'codex','fake','local','error','now',?4)", params![id,title,manual,directory.map(path_to_blob)]).unwrap();
        }
        connection.execute_batch("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','project','task','{}');").unwrap();
        migrate_schema(&connection, None).unwrap();
        let overrides = || {
            let mut statement = connection
                .prepare(
                    "SELECT session_id,session_title_override FROM sessions ORDER BY session_id",
                )
                .unwrap();
            statement
                .query_map([], |row| {
                    Ok((row.get::<_, String>(0)?, row.get::<_, Option<String>>(1)?))
                })
                .unwrap()
                .collect::<rusqlite::Result<Vec<_>>>()
                .unwrap()
        };
        assert_eq!(
            overrides(),
            vec![
                ("bundle".into(), None),
                ("child".into(), Some("bundle via fake".into())),
                ("custom".into(), Some("Fix the parser".into())),
                ("empty".into(), Some("a via ".into())),
                ("moved".into(), None),
                ("project".into(), None),
                ("rename".into(), Some("My manual name".into())),
                ("repeated".into(), Some("a via b via c".into())),
                ("unicode".into(), Some("a via b\u{2003}c".into())),
                ("words".into(), Some("a b via c".into()))
            ]
        );
        let mut statement = connection
            .prepare(
                "SELECT session_id FROM sessions WHERE updated_at <> 'now' ORDER BY session_id",
            )
            .unwrap();
        let touched = statement
            .query_map([], |row| row.get::<_, String>(0))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        drop(statement);
        assert_eq!(touched, ["bundle", "moved", "project"]);
        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        connection
            .execute(
                "UPDATE sessions SET session_title_override=title WHERE session_id='bundle'",
                [],
            )
            .unwrap();
        let before = overrides();
        migrate_schema(&connection, None).unwrap();
        assert_eq!(overrides(), before);
    }

    fn assert_divergent_history_upgrades(revision: i64, project_history: bool, interrupt: bool) {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("divergent-history.sqlite");
        let connection = Connection::open(&path).unwrap();
        create_legacy_baseline_schema(&connection).unwrap();
        connection.execute_batch(&format!(
            "INSERT INTO session_contexts(session_id,bundle_id,created_at)
                 VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at,project_directory)
                 VALUES ('kept','Keep my work','codex','codex','local','error','now',X'2F7265706F');
             INSERT INTO materialized_sessions(session_id) VALUES ('kept');
             INSERT INTO session_turn_usage VALUES ('kept','turn',1,1,'{{\"command_id\":\"turn\",\"completed_ordinal\":1,\"completed_at_ms\":100,\"outcome\":{{\"kind\":\"completed\",\"stop_reason\":\"EndTurn\"}}}}');
             INSERT INTO session_provider_cost VALUES ('kept','{{\"amount\":1}}');
             CREATE TRIGGER stop_at_revision BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > {revision}
                 BEGIN SELECT RAISE(ABORT,'fixture migration boundary'); END;"
        )).unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        connection
            .execute_batch("DROP TRIGGER stop_at_revision")
            .unwrap();
        assert_eq!(read_schema_state(&connection).unwrap().revision, revision);
        if project_history {
            connection
                .execute_batch(include_str!("project_catalog_v67.sql"))
                .unwrap();
            connection
                .execute_batch(
                    "INSERT INTO project_catalog VALUES ('project','key','{}',0);
                 INSERT INTO project_aliases VALUES ('alias','project','{}',1);
                 INSERT INTO project_session_aliases VALUES ('kept','alias');
                 UPDATE sessions SET project_json='{\"kept\":true}';",
                )
                .unwrap();
        }
        if interrupt {
            connection
                .execute_batch(
                    "CREATE TRIGGER interrupt_reconciliation BEFORE INSERT ON schema_migrations
                 WHEN NEW.version=69 BEGIN SELECT RAISE(ABORT,'interrupted reconciliation'); END;",
                )
                .unwrap();
            assert!(migrate_schema(&connection, None).is_err());
            drop(connection);
            let connection = Connection::open(&path).unwrap();
            assert_eq!(read_schema_state(&connection).unwrap().revision, 68);
            connection
                .execute_batch("DROP TRIGGER interrupt_reconciliation")
                .unwrap();
        } else {
            drop(connection);
        }

        let writer = open_writer(&path).unwrap();
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert!(state.ensure_supported_by(68).is_err());
        assert!(state.ensure_supported_by(67).is_err());
        if project_history {
            let snapshot: String = writer
                .query_row(
                    "SELECT project_json FROM sessions WHERE session_id='kept'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(snapshot, r#"{"kept":true}"#);
            let alias: (String, i64) = writer.query_row(
                "SELECT canonical_id,config_pending FROM project_aliases WHERE bundle_id='alias'", [],
                |row| Ok((row.get(0)?, row.get(1)?))
            ).unwrap();
            assert_eq!(alias, ("project".to_owned(), 1));
        }
        // Rebuilding sessions must retain discovery triggers and admit the new state.
        writer.execute_batch(
            "UPDATE sessions SET state='startup-cleanup',project_directory=X'2F6E6577' WHERE session_id='kept';
             INSERT INTO session_turn_selections(session_id,command_id,model,effort) VALUES ('kept','turn','model','high');"
        ).unwrap();
        let changed: Vec<u8> = writer
            .query_row(
                "SELECT directory FROM project_discovery_changes ORDER BY sequence DESC LIMIT 1",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(changed, b"/new");
        writer
            .execute("DELETE FROM sessions WHERE session_id='kept'", [])
            .unwrap();
        let usage: String = writer
            .query_row("SELECT body FROM session_turn_usage", [], |row| row.get(0))
            .unwrap();
        assert_eq!(deserialize_turn_outcome(&usage).unwrap().command_id, "turn");
        let cost: String = writer
            .query_row("SELECT body FROM session_provider_cost", [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(cost, r#"{"amount":1}"#);
        assert!(
            !writer
                .prepare("PRAGMA foreign_key_check")
                .unwrap()
                .exists([])
                .unwrap()
        );
        drop(writer);
        forget_verified_schema(&path);
        assert_eq!(
            read_schema_state(&open_writer(&path).unwrap())
                .unwrap()
                .revision,
            SCHEMA_VERSION
        );
    }

    #[test]
    fn divergent_accounting_revision_67_preserves_usage_and_adds_projects() {
        assert_divergent_history_upgrades(67, false, false);
    }

    #[test]
    fn divergent_cleanup_revision_68_preserves_usage_and_adds_projects() {
        assert_divergent_history_upgrades(68, false, false);
    }

    #[test]
    fn divergent_project_revision_67_preserves_aliases_snapshots_and_usage() {
        assert_divergent_history_upgrades(66, true, false);
    }

    #[test]
    fn divergent_project_reconciliation_resumes_after_interruption() {
        assert_divergent_history_upgrades(66, true, true);
    }

    #[test]
    fn move_ownership_upgrade_retains_sources_and_refuses_previous_daemons() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("move.sqlite");
        let connection = open_writer(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 63);
        connection.execute_batch("DROP TABLE retained_move_sources; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=64; UPDATE schema_compatibility SET minimum_compatible_version=63 WHERE singleton=1; DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version=63;").unwrap();
        drop(connection);
        forget_verified_schema(&path);
        let upgraded = open_writer(&path).unwrap();
        let schema = read_schema_state(&upgraded).unwrap();
        assert!(schema.ensure_supported_by(63).is_err());
        upgraded.execute("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES ('move-one','session-one','{}','[]','now')", []).unwrap();
        drop(upgraded);
        let reopened = open_writer(&path).unwrap();
        let count: i64 = reopened
            .query_row("SELECT count(*) FROM retained_move_sources", [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(count, 1);
    }

    #[test]
    fn ec2_move_ownership_upgrade_is_atomic_and_preserves_existing_moves() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("ec2-move-migration.sqlite3");
        save_session_to(&path, &super::super::tests::session("source", "project")).unwrap();
        stamp_schema_version(&path, 70);
        let old = Connection::open(&path).unwrap();
        old.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version=69;
             INSERT INTO session_moves(session_id,operation_id,operation_json)
                 VALUES('source','existing-move','{\"operation_id\":\"existing-move\"}');
             CREATE TRIGGER stop_ec2_move_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=71 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;",
        )
        .unwrap();
        assert!(migrate_schema(&old, None).is_err());
        let state = read_schema_state(&old).unwrap();
        assert_eq!(state.revision, 70);
        assert_eq!(state.minimum_compatible, Some(69));
        old.execute_batch("DROP TRIGGER stop_ec2_move_migration")
            .unwrap();
        drop(old);
        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(70).is_err());
        assert!(
            state
                .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
                .is_ok()
        );
        assert!(
            state
                .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION - 1)
                .is_err()
        );
        assert_eq!(upgraded.query_row("SELECT close_requested_operation_id FROM session_moves WHERE session_id='source'", [], |row| row.get::<_, Option<String>>(0)).unwrap(), None);
        let preserved: String = upgraded
            .query_row(
                "SELECT operation_json FROM session_moves WHERE session_id='source'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(preserved, r#"{"operation_id":"existing-move"}"#);
        assert_eq!(
            upgraded
                .query_row(
                    "SELECT count(*) FROM sessions WHERE session_id='source'",
                    [],
                    |row| row.get::<_, i64>(0)
                )
                .unwrap(),
            1
        );
    }

    #[test]
    fn title_migration_caps_old_titles_preserves_short_titles_and_is_compatible() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("title-migration.sqlite3");
        let titles = [
            ("long", Some("word ".repeat(20_000))),
            ("unicode", Some("界".repeat(257))),
            ("exact", Some("界".repeat(256))),
            ("short", Some("  Keep\nthis title  ".into())),
            ("unset", None),
        ];
        for (id, _) in &titles {
            let mut session = super::super::tests::session(id, "project");
            session.state = SessionState::Stopped;
            save_session_to(&path, &session).unwrap();
        }
        stamp_schema_version(&path, 69);
        let old = Connection::open(&path).unwrap();
        old.execute_batch(
            "UPDATE schema_compatibility SET minimum_compatible_version=69;
             CREATE TRIGGER stop_after_title_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=71 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;",
        )
        .unwrap();
        for (id, title) in &titles {
            old.execute(
                "UPDATE sessions SET acp_session_title=?2 WHERE session_id=?1",
                params![id, title],
            )
            .unwrap();
        }
        assert!(migrate_schema(&old, None).is_err());
        let upgraded = old;
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, 70);
        assert_eq!(state.minimum_compatible, Some(69));
        state.ensure_supported_by(69).unwrap();
        for (id, original) in &titles {
            let stored: Option<String> = upgraded
                .query_row(
                    "SELECT acp_session_title FROM sessions WHERE session_id=?1",
                    [id],
                    |row| row.get(0),
                )
                .unwrap();
            let expected = match *id {
                "long" => Some(format!("{}word…", "word ".repeat(50))),
                "unicode" => Some(format!("{}…", "界".repeat(255))),
                _ => original.clone(),
            };
            assert_eq!(stored, expected, "session {id}");
            assert!(stored.is_none_or(|title| title.chars().count() <= 256));
        }
        upgraded
            .execute_batch("DROP TRIGGER stop_after_title_migration")
            .unwrap();
        drop(upgraded);
        forget_verified_schema(&path);
        drop(open_writer(&path).unwrap());
    }

    #[test]
    fn interrupted_title_migration_rolls_back_titles_and_revision() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("title-migration-interrupted.sqlite3");
        save_session_to(&path, &super::super::tests::session("old", "project")).unwrap();
        stamp_schema_version(&path, 69);
        let original = "word ".repeat(20_000);
        let old = Connection::open(&path).unwrap();
        old.execute("UPDATE sessions SET acp_session_title=?1", [&original])
            .unwrap();
        old.execute_batch(
            "CREATE TRIGGER stop_title_migration BEFORE INSERT ON schema_migrations
             WHEN NEW.version=70 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;",
        )
        .unwrap();
        assert!(migrate_schema(&old, None).is_err());
        assert_eq!(read_schema_state(&old).unwrap().revision, 69);
        let stored: String = old
            .query_row("SELECT acp_session_title FROM sessions", [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(stored, original);
        old.execute_batch("DROP TRIGGER stop_title_migration")
            .unwrap();
        drop(old);
        drop(open_writer(&path).unwrap());
        assert!(
            load_state_from(&path).unwrap().sessions["old"]
                .acp_session_title
                .as_ref()
                .unwrap()
                .chars()
                .count()
                <= 256
        );
    }

    #[test]
    fn revision_170_preferences_are_additive_and_survive_reopening() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("170.sqlite3");
        let connection = open_writer(&path).unwrap();
        restore_pre188_github_query(&connection);
        connection.execute_batch("DROP TABLE quota_preferred_profiles; DROP TABLE guardian_reviews; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=170; UPDATE schema_compatibility SET minimum_compatible_version=169; PRAGMA user_version=169;").unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(169).is_err());
        connection
            .execute(
                "INSERT INTO quota_preferred_profiles(profile_id) VALUES (?1)",
                ["pinned"],
            )
            .unwrap();
        drop(connection);
        let connection = open_writer(&path).unwrap();
        let profile: String = connection
            .query_row(
                "SELECT profile_id FROM quota_preferred_profiles",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(profile, "pinned");
    }

    #[test]
    fn revision_169_in_place_destination_committed_round_trips_and_refuses_revision_168() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("169.sqlite3");
        let session = super::super::tests::session("cross-harness", "project");
        save_session_to(&path, &session).unwrap();
        stamp_schema_version(&path, 168);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(168).is_err());

        let mut operation = super::super::session_move::tests::operation(&session);
        operation.in_place = true;
        operation.in_place_state.fence_dispatch("store-1".into());
        operation.in_place_state.mark_destination_committed();
        let encoded = serde_json::to_string(&operation).unwrap();
        connection
            .execute(
                "INSERT INTO session_moves(session_id, operation_id, operation_json) VALUES (?1, ?2, ?3)",
                params![session.id, operation.operation_id, encoded],
            )
            .unwrap();
        let stored: String = connection
            .query_row(
                "SELECT operation_json FROM session_moves WHERE session_id=?1",
                [&session.id],
                |row| row.get(0),
            )
            .unwrap();
        let decoded: mj_core::state::MoveOperation = serde_json::from_str(&stored).unwrap();
        assert_eq!(decoded, operation);
    }

    #[test]
    fn close_kind_migration_backfills_stopped_and_destroying_sessions() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("close-kind.sqlite3");
        for id in [
            "parent",
            "resumable",
            "closed",
            "destroying",
            "destroying-suspend",
            "destroying-closed-child",
            "destroying-archive",
            "destroying-resumable-child",
            "destroying-nonresumable-child",
            "destroying-with-checkpoint-retiring",
            "closing-closed",
            "closing-resumable",
            "running",
        ] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        stamp_schema_version(&path, COMMAND_RESULTS_REVISION);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("DELETE FROM session_checkpoints; UPDATE sessions SET state='stopped' WHERE session_id IN ('parent','resumable','closed'); UPDATE sessions SET state='destroying' WHERE session_id IN ('destroying','destroying-suspend','destroying-closed-child','destroying-archive','destroying-with-checkpoint-retiring','destroying-resumable-child','destroying-nonresumable-child'); UPDATE sessions SET state='closing' WHERE session_id IN ('closing-closed','closing-resumable'); UPDATE sessions SET state='running' WHERE session_id='running'; INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('resumable','parent','r','{\"resume_with_parent\":true}'), ('closed','parent','c','{}'), ('destroying-closed-child','parent','dc','{}'), ('destroying-resumable-child','parent','dr','{\"resume_with_parent\":true}'), ('destroying-nonresumable-child','parent','dn','{}'), ('closing-closed','parent','cc','{}'), ('closing-resumable','parent','cr','{\"resume_with_parent\":true}'); INSERT INTO session_suspend_generations(session_id, generation) VALUES ('destroying-suspend', 1), ('destroying-closed-child', 1); INSERT INTO session_checkpoints(session_id, archive_path, sha256, created_at, event_frontier) VALUES ('destroying-archive', CAST('archive' AS BLOB), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'now', 1), ('destroying-with-checkpoint-retiring', CAST('archive' AS BLOB), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'now', 1); INSERT INTO environments(environment_id, owner_session_id, phase, placement_json) VALUES ('retiring-env','destroying-with-checkpoint-retiring','retiring','{}');").unwrap();
        migrate_schema(&connection, None).unwrap();
        for (id, expected) in [
            ("parent", Some("suspend")),
            ("resumable", Some("suspend")),
            ("closed", Some("close")),
            ("destroying", Some("close")),
            ("destroying-suspend", Some("suspend")),
            ("destroying-closed-child", Some("suspend")),
            ("destroying-archive", Some("suspend")),
            ("destroying-resumable-child", Some("suspend")),
            ("destroying-nonresumable-child", Some("close")),
            ("destroying-with-checkpoint-retiring", Some("close")),
            ("closing-closed", None),
            ("closing-resumable", None),
            ("running", None),
        ] {
            let actual: Option<String> = connection
                .query_row(
                    "SELECT close_kind FROM sessions WHERE session_id=?1",
                    [id],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(actual.as_deref(), expected, "{id}");
        }
        assert_eq!(
            read_schema_state(&connection).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
    }

    // Breaking: a daemon older than revision 187 rewrites a session's runtime
    // without `os`, and the session would then run POSIX commands on a
    // Windows host.
    #[test]
    fn windows_target_migration_refuses_older_daemons_and_the_hosts_system_stays_in_the_runtime() {
        use mj_core::config::{PermissionMode, SshConnection, SshHostOs, TargetTemplate};
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("windows-target.sqlite3");
        let template = |os| TargetTemplate::SshBare {
            ssh: SshConnection {
                host: "win.test".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
                os,
            },
            permissions: PermissionMode::Guardian,
            workspace_prefix: ".local/share/hel/workspaces".into(),
        };
        for (id, os) in [
            ("posix-session", SshHostOs::Posix),
            ("windows-session", SshHostOs::Windows),
        ] {
            let mut record = super::super::tests::session(id, "project");
            record.target_runtime = Some((&template(os)).into());
            record.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
                host: "win.test".into(),
                // Each host spells its workspace its own way.
                workspace: std::path::PathBuf::from(if os.is_windows() {
                    format!(r".local\share\hel\workspaces\{id}")
                } else {
                    format!(".local/share/hel/workspaces/{id}")
                }),
                worker_id: None,
            }));
            save_session_to(&path, &record).unwrap();
        }
        stamp_schema_version(&path, CLOSE_KIND_REVISION);
        let connection = Connection::open(&path).unwrap();
        assert_eq!(
            read_schema_state(&connection).unwrap().revision,
            CLOSE_KIND_REVISION
        );
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(WINDOWS_SSH_TARGET_REVISION, 187);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(CLOSE_KIND_REVISION).is_err());
        assert!(state.ensure_supported_by(SCHEMA_VERSION).is_ok());

        // The system is in the stored runtime of the session and of its
        // environment worker; a POSIX one stores nothing new.
        for (id, expected) in [("posix-session", false), ("windows-session", true)] {
            for query in [
                "SELECT target_runtime_json FROM sessions WHERE session_id=?1",
                "SELECT runtime_json FROM environment_workers WHERE worker_session_id=?1",
            ] {
                let stored: String = connection.query_row(query, [id], |row| row.get(0)).unwrap();
                assert_eq!(
                    stored.contains(r#""os":"windows""#),
                    expected,
                    "{id}: {stored}"
                );
                assert!(!stored.contains(r#""os":"posix""#));
            }
        }
        let loaded = load_state_from(&path).unwrap();
        assert_eq!(
            loaded.sessions["windows-session"]
                .target_runtime
                .as_deref()
                .unwrap()
                .host_os(),
            SshHostOs::Windows
        );
        assert_eq!(
            loaded.sessions["posix-session"]
                .target_runtime
                .as_deref()
                .unwrap()
                .host_os(),
            SshHostOs::Posix
        );
    }

    #[test]
    fn migration_168_preserves_sessions_and_refuses_revision_167() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("168.sqlite3");
        save_session_to(&path, &super::super::tests::session("kept", "project")).unwrap();
        let connection = Connection::open(&path).unwrap();
        restore_pre188_github_query(&connection);
        connection.execute_batch("DROP TABLE mailbox_delivery_state; DROP TABLE subagent_turn_handbacks; DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=168; UPDATE schema_compatibility SET minimum_compatible_version=167; PRAGMA user_version=167;").unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(167).is_err());
        assert_eq!(
            connection
                .query_row(
                    "SELECT count(*) FROM sessions WHERE session_id='kept'",
                    [],
                    |row| row.get::<_, i64>(0)
                )
                .unwrap(),
            1
        );
        connection.execute_batch("PRAGMA foreign_keys=ON; INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms) VALUES ('kept','key',1); DELETE FROM sessions WHERE session_id='kept';").unwrap();
        assert_eq!(
            connection
                .query_row("SELECT count(*) FROM mailbox_delivery_state", [], |row| row
                    .get::<_, i64>(0))
                .unwrap(),
            0
        );
    }

    #[test]
    fn github_revision_167_migrates_creators_and_seeds_tool_cursors() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("github-167.sqlite3");
        save_session_to(&path, &super::super::tests::session("creator", "project")).unwrap();
        save_session_to(&path, &super::super::tests::session("follower", "project")).unwrap();
        let c = Connection::open(&path).unwrap();
        restore_github_v166_schema(&c);
        c.execute_batch("INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at,creator_session_id) VALUES ('a','b',1,'issue','title','url','2026','creator'),('a','b',2,'pull_request','title','url','2026',NULL);
            INSERT INTO github_watch_classifications VALUES ('a','b',2,'follower','pull_request','title','url','2026',1,0);
            INSERT INTO materialized_sessions(session_id,applied_event_ordinal) VALUES ('creator',42) ON CONFLICT(session_id) DO UPDATE SET applied_event_ordinal=42;
            INSERT INTO mailbox_reset_frontiers VALUES ('creator',12) ON CONFLICT(session_id) DO UPDATE SET through_ordinal=12;
            DROP TABLE mailbox_delivery_state; DROP TABLE subagent_turn_handbacks;
            DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version>=167;
            UPDATE schema_compatibility SET minimum_compatible_version=165;
            PRAGMA user_version=166;").unwrap();
        migrate_schema(&c, None).unwrap();
        assert_eq!(
            c.query_row("SELECT count(*) FROM github_watch_items", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            1
        );
        assert_eq!(
            c.query_row(
                "SELECT session_id FROM github_watch_subscriptions",
                [],
                |r| r.get::<_, String>(0)
            )
            .unwrap(),
            "creator"
        );
        assert_eq!(c.query_row("SELECT scanned_update_ordinal,clear_ordinal FROM github_watch_tool_cursors WHERE session_id='creator'",[],|r|Ok((r.get::<_,i64>(0)?,r.get::<_,i64>(1)?))).unwrap(),(42,12));
        for name in [
            "github_watch_classifications",
            "github_watch_classification_failures",
        ] {
            assert_eq!(
                c.query_row(
                    "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?1",
                    [name],
                    |r| r.get::<_, i64>(0)
                )
                .unwrap(),
                0
            );
        }
        assert_eq!(c.execute("INSERT INTO github_watch_subscriptions VALUES ('a','b',3,'missing','participant','2026')",[]).unwrap(),0);
        assert_eq!(c.execute("INSERT INTO github_watch_self_actions VALUES ('a','b',3,'missing','tool',NULL,NULL,1,2)",[]).unwrap(),0);
        assert_eq!(
            read_schema_state(&c).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
    }

    #[test]
    fn github_timeline_migration_resets_progress_and_keeps_watches() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("github-migration.sqlite3");
        drop(open_writer(&path).unwrap());
        save_session_to(&path, &super::super::tests::session("creator", "project")).unwrap();
        stamp_schema_version(&path, 84);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch(
            "INSERT INTO github_watch_cursors(owner,repo,items_watermark_at,items_watermark_id,items_etag,comments_cursor)
                 VALUES ('acme','repo','2020-01-01T00:00:00Z',1,'etag','2020-01-01T00:00:00Z');
             INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at,pull_request_etag,pull_request_state)
                 VALUES ('acme','repo',42,'creator','pull_request','keep title','https://example.com/42','2020-01-01T00:00:00Z','etag','closed');
             INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                 VALUES ('acme','repo',42,'creator','pull_request','keep title','https://example.com/42','2020-01-01T00:00:00Z',1,1);"
        ).unwrap();
        drop(connection);
        let before = Utc::now().timestamp_millis();
        let writer = open_writer(&path).unwrap();
        let (cursor, start): (String, String) = writer
            .query_row(
                "SELECT updated_at, watch_started_at FROM github_watch_cursors",
                [],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .unwrap();
        assert_eq!(cursor, start);
        assert_eq!(
            writer
                .query_row(
                    "SELECT reconciled_through FROM github_watch_cursors",
                    [],
                    |row| row.get::<_, String>(0)
                )
                .unwrap(),
            start
        );
        assert_eq!(
            writer
                .query_row(
                    "SELECT last_reconciled_at_ms FROM github_watch_cursors",
                    [],
                    |row| row.get::<_, Option<i64>>(0)
                )
                .unwrap(),
            None
        );
        assert!(
            chrono::DateTime::parse_from_rfc3339(&cursor)
                .unwrap()
                .timestamp_millis()
                >= before
        );
        let (title, timeline, processed, id): (String, String, String, i64) = writer
            .query_row(
                "SELECT title,timeline_at,processed_at,timeline_id FROM github_watch_items",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
            )
            .unwrap();
        assert_eq!(title, "keep title");
        assert_eq!(timeline, start);
        assert_eq!(processed, start);
        assert_eq!(id, 0);
        assert_eq!(
            writer
                .query_row(
                    "SELECT session_id FROM github_watch_subscriptions",
                    [],
                    |r| r.get::<_, String>(0)
                )
                .unwrap(),
            "creator"
        );
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(84).is_err());
    }

    #[test]
    fn origin_delta_archive_migration_fences_legacy_readers_and_writers() {
        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch(
                "CREATE TABLE schema_compatibility (
                singleton INTEGER PRIMARY KEY,
                minimum_compatible_version INTEGER NOT NULL
            );
            INSERT INTO schema_compatibility VALUES (1, 137);
            CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT);
            INSERT INTO schema_migrations VALUES (143, 'previous release');
            PRAGMA user_version = 143;",
            )
            .unwrap();
        read_schema_state(&connection)
            .unwrap()
            .ensure_supported_by(143)
            .unwrap();

        migrate_origin_delta_archives(&connection).unwrap();

        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.minimum_compatible, Some(144));
        assert!(state.ensure_supported_by(143).is_err());
        state.ensure_supported_by(144).unwrap();
    }

    /// Revision 130 is breaking. Build a store at revision 129 with a watch, its
    /// triggers and queued mail, migrate it, and check what survives and what an
    /// older build is told.
    #[test]
    fn watch_followers_migration_keeps_rows_and_refuses_older_builds() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("watch-followers.sqlite3");
        drop(open_writer(&path).unwrap());
        for id in ["creator", "follower"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        // Rebuild the table as revision 129 had it: a creator is required, and
        // there are no lifecycle columns. Rewinding the ledger makes the next
        // open apply revision 130.
        let connection = Connection::open(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        legacy_schema::ensure_session_container_override_columns(&connection).unwrap();
        connection
            .execute_batch(
                "DROP TRIGGER IF EXISTS session_rows_deleted;
                 DROP TRIGGER IF EXISTS session_rows_destroyed;
                 DROP TRIGGER IF EXISTS github_watch_items_live_creator;
                 DROP TABLE github_watch_items;
                 CREATE TABLE github_watch_items (
                     owner TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL,
                     creator_session_id TEXT NOT NULL,
                     kind TEXT NOT NULL CHECK(kind IN ('issue', 'pull_request')),
                     title TEXT NOT NULL, url TEXT NOT NULL, created_at TEXT NOT NULL,
                     timeline_at TEXT NOT NULL DEFAULT '', timeline_id INTEGER NOT NULL DEFAULT 0,
                     review_comments_at TEXT NOT NULL DEFAULT '', review_comments_id INTEGER NOT NULL DEFAULT 0,
                     processed_at TEXT NOT NULL DEFAULT '',
                     PRIMARY KEY(owner, repo, number)
                 ) STRICT;
                 CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = OLD.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = OLD.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = OLD.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = OLD.session_id;
                 END;
                 CREATE TRIGGER session_rows_destroyed
                     AFTER UPDATE OF state ON sessions
                     WHEN NEW.state = 'destroyed-with-data-loss' BEGIN
                     DELETE FROM mailbox_outbox WHERE target_session_id = NEW.session_id;
                     DELETE FROM github_watch_items WHERE creator_session_id = NEW.session_id;
                     DELETE FROM github_watch_classifications WHERE session_id = NEW.session_id;
                     DELETE FROM github_watch_classification_failures WHERE session_id = NEW.session_id;
                 END;
                 CREATE TRIGGER github_watch_items_live_creator
                     BEFORE INSERT ON github_watch_items
                     WHEN NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.creator_session_id AND state <> 'destroyed-with-data-loss')
                     BEGIN SELECT RAISE(IGNORE); END;
                 INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at,
                         timeline_at,timeline_id,review_comments_at,review_comments_id,processed_at)
                     VALUES ('acme','repo',7,'creator','pull_request','kept','https://example.com/7','c',
                         't1',11,'r1',12,'p1');
                 INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                     VALUES ('acme','repo',7,'follower','pull_request','kept','https://example.com/7','c',1,0);
                 INSERT INTO github_watch_classifications(owner,repo,number,session_id,kind,title,url,created_at,interested,created)
                     VALUES ('acme','repo',9,'follower','pull_request','batch','https://example.com/9','2020-01-01T00:00:00Z',1,0),
                            ('acme','repo',10,'follower','issue','not a PR','https://example.com/10','c',1,0),
                            ('acme','repo',11,'follower','pull_request','not interested','https://example.com/11','c',0,0);
                 INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at)
                     VALUES ('queued','creator','{}',1,'c');
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 130;
                 UPDATE schema_compatibility SET minimum_compatible_version = 126;
                 PRAGMA user_version = 129;",
            )
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);

        let writer = Connection::open(&path).unwrap();
        writer.execute_batch("CREATE TRIGGER stop_before_167 BEFORE INSERT ON schema_migrations WHEN NEW.version=167 BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;").unwrap();
        assert!(
            migrate_schema(&writer, None)
                .unwrap_err()
                .to_string()
                .contains("fixture boundary")
        );
        writer
            .execute_batch("DROP TRIGGER stop_before_167;")
            .unwrap();
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, 166);
        assert_eq!(state.minimum_compatible, Some(165));
        // A revision-129 build must refuse to read or write the store.
        assert!(state.ensure_supported_by(129).is_err());
        let kept: (String, String, i64, String, i64, String, Option<String>) = writer
            .query_row(
                "SELECT creator_session_id, timeline_at, timeline_id, review_comments_at,
                        review_comments_id, processed_at, lifecycle_event_key
                 FROM github_watch_items WHERE number = 7",
                [],
                |row| {
                    Ok((
                        row.get(0)?,
                        row.get(1)?,
                        row.get(2)?,
                        row.get(3)?,
                        row.get(4)?,
                        row.get(5)?,
                        row.get(6)?,
                    ))
                },
            )
            .unwrap();
        assert_eq!(
            kept,
            (
                "creator".into(),
                "t1".into(),
                11,
                "r1".into(),
                12,
                "p1".into(),
                None
            )
        );
        // A PR a session was told about before the upgrade is watched from the
        // migration on, with no creator; an issue or an uninterested pair is not.
        let backfilled: Vec<(i64, Option<String>, String, bool)> = writer
            .prepare(
                "SELECT number, creator_session_id, created_at, timeline_at > '2026'
                 FROM github_watch_items WHERE number <> 7 ORDER BY number",
            )
            .unwrap()
            .query_map([], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?))
            })
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert_eq!(
            backfilled,
            vec![(9, None, "2020-01-01T00:00:00Z".to_owned(), true)]
        );
        for (table, expected) in [("mailbox_outbox", 1), ("github_watch_classifications", 4)] {
            assert_eq!(
                writer
                    .query_row(&format!("SELECT count(*) FROM {table}"), [], |row| row
                        .get::<_, i64>(0))
                    .unwrap(),
                expected,
                "{table}"
            );
        }
        // The rebuilt table accepts a watch with no creator, and its triggers
        // work: the follower keeps the watch alive when the creator goes.
        writer
            .execute(
                "INSERT INTO github_watch_items(owner,repo,number,creator_session_id,kind,title,url,created_at)
                 VALUES ('acme','repo',8,NULL,'pull_request','batch','u','c')",
                [],
            )
            .unwrap();
        writer
            .execute("DELETE FROM sessions WHERE session_id = 'creator'", [])
            .unwrap();
        let creators: Vec<(i64, Option<String>)> = writer
            .prepare("SELECT number, creator_session_id FROM github_watch_items ORDER BY number")
            .unwrap()
            .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert_eq!(creators, vec![(7, None), (8, None), (9, None)]);
        assert_eq!(
            writer
                .query_row("SELECT count(*) FROM mailbox_outbox", [], |row| row
                    .get::<_, i64>(0))
                .unwrap(),
            0,
            "mail addressed to the deleted creator goes with it"
        );
        migrate_schema(&writer, None).unwrap();
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
    }

    #[test]
    fn recent_revisions_upgrade_directly_and_preserve_user_data() {
        // Keep the exhaustive interruption matrix focused on the newest
        // migration history. Replaying every revision from revision 1 turned
        // this into the slowest test in the suite by far on a slow disk; the
        // complete revision-1 path has its own uninterrupted test below.
        const TEST_REVISION_FLOOR: i64 = SCHEMA_VERSION - 10;
        for revision in TEST_REVISION_FLOOR..SCHEMA_VERSION {
            let directory = tempfile::tempdir().unwrap();
            let path = directory.path().join("mj.sqlite3");
            let connection = Connection::open(&path).unwrap();
            // Building the store as it stood at `revision` is fixture work
            // that only this process reads. Flushed, it is one disk flush per
            // historical step for every revision.
            connection
                .execute_batch("PRAGMA synchronous = OFF;")
                .unwrap();
            create_legacy_baseline_schema(&connection).unwrap();
            connection.execute_batch(
                "INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                     target_template_id, state, updated_at, native_session_id)
                     VALUES ('old-session', 'Keep my work', 'codex', 'codex', 'local', 'error',
                         '2026-01-01T00:00:00Z', 'native-original');
                 INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('old-session', 1, '2026-01-01T00:00:00Z', 'Keep my prompt');"
            ).unwrap();
            // Interrupt at each historical transaction boundary. Closing the
            // connection rolls back the interrupted step, exactly as a killed
            // updater would. Reopening must resume without manual cleanup.
            connection
                .execute_batch(&format!(
                    "CREATE TRIGGER stop_at_revision BEFORE INSERT ON schema_migrations
                 WHEN NEW.version > {revision}
                 BEGIN SELECT RAISE(ABORT, 'fixture migration boundary'); END;"
                ))
                .unwrap();
            assert!(migrate_schema(&connection, None).is_err());
            drop(connection);
            let connection = Connection::open(&path).unwrap();
            let found: i64 = connection
                .query_row("PRAGMA user_version", [], |row| row.get(0))
                .unwrap();
            assert_eq!(found, revision);
            connection
                .execute_batch("DROP TRIGGER stop_at_revision")
                .unwrap();
            connection.execute("INSERT INTO startup_steps(session_id, command_id, step_json, phase) VALUES('old-session','legacy-startup',?1,'pending')",
                    [r#"{"Prompt":{"text":"Keep my queued prompt","inherited_draft":null}}"#]).unwrap();
            drop(connection);

            let writer =
                open_writer(&path).unwrap_or_else(|error| panic!("revision {revision}: {error:#}"));
            let schema = read_schema_state(&writer).unwrap();
            assert_eq!(schema.revision, SCHEMA_VERSION);
            assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
            assert!(
                schema
                    .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION - 1)
                    .is_err()
            );
            assert_eq!(
                writer
                    .query_row("PRAGMA integrity_check", [], |row| row.get::<_, String>(0))
                    .unwrap(),
                "ok"
            );
            assert!(
                !writer
                    .prepare("PRAGMA foreign_key_check")
                    .unwrap()
                    .exists([])
                    .unwrap()
            );
            drop(writer);
            let reader = open_reader_strict(&path).unwrap();
            let prompt: String = reader
                .query_row("SELECT text FROM prompt_history", [], |row| row.get(0))
                .unwrap();
            assert_eq!(prompt, "Keep my prompt");
            let pending: String = reader
                .query_row(
                    "SELECT step_json FROM startup_steps WHERE command_id='legacy-startup'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert!(
                matches!(serde_json::from_str::<crate::database::StartupStep>(&pending).unwrap(),
                    crate::database::StartupStep::Prompt { text, prompt: None, encoded_draft: None, .. }
                        if text == "Keep my queued prompt")
            );
            let state = load_state_from(&path).unwrap();
            assert_eq!(state.sessions["old-session"].title, "Keep my work");
            assert_eq!(
                state.sessions["old-session"].native_session_id.as_deref(),
                Some("native-original")
            );
            drop(reader);
            // A fresh writer process must not apply any migration twice.
            forget_verified_schema(&path);
            drop(open_writer(&path).unwrap());
        }
    }

    #[test]
    fn legacy_v1_upgrades_to_current_in_one_pass_and_preserves_user_data() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch("PRAGMA synchronous = OFF;")
            .unwrap();
        connection
            .execute_batch(include_str!("legacy_v1.sql"))
            .unwrap();
        connection
            .execute_batch(
                "INSERT INTO session_contexts(session_id,bundle_id,created_at)
                     VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                     target_template_id, state, updated_at, native_session_id)
                     VALUES ('old-session', 'Keep my work', 'codex', 'codex', 'local', 'error',
                         '2026-01-01T00:00:00Z', 'native-original');
                 INSERT INTO prompt_history(session_id, event_sequence, submitted_at, text)
                     VALUES ('old-session', 1, '2026-01-01T00:00:00Z', 'Keep my prompt');",
            )
            .unwrap();
        super::super::legacy_schema::migrate_to_baseline(&connection).unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert_eq!(
            connection
                .query_row("PRAGMA integrity_check", [], |row| row.get::<_, String>(0))
                .unwrap(),
            "ok"
        );
        assert!(
            !connection
                .prepare("PRAGMA foreign_key_check")
                .unwrap()
                .exists([])
                .unwrap()
        );
        let prompt: String = connection
            .query_row("SELECT text FROM prompt_history", [], |row| row.get(0))
            .unwrap();
        assert_eq!(prompt, "Keep my prompt");
        let preserved: (String, Option<String>) = connection
            .query_row(
                "SELECT title, native_session_id FROM sessions WHERE session_id='old-session'",
                [],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .unwrap();
        assert_eq!(
            preserved,
            ("Keep my work".into(), Some("native-original".into()))
        );
    }

    #[test]
    fn consolidated_baseline_matches_the_replayed_migration_ladder() {
        // Fresh stores start from baseline.sql at the newest consolidated
        // revision; existing stores replay the same migrations from the
        // revision-33 baseline. Both must build the same schema.
        let fresh = Connection::open_in_memory().unwrap();
        migrate_schema(&fresh, None).unwrap();
        let replayed = Connection::open_in_memory().unwrap();
        create_legacy_baseline_schema(&replayed).unwrap();
        migrate_schema(&replayed, None).unwrap();
        assert_eq!(
            read_schema_state(&fresh).unwrap().revision,
            read_schema_state(&replayed).unwrap().revision
        );
        assert_eq!(schema_objects(&fresh), schema_objects(&replayed));
    }

    #[test]
    fn revision_77_makes_prompt_ordinals_nullable_and_preserves_history() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = Connection::open(&path).unwrap();
        create_baseline_schema(&connection).unwrap();
        migrate_schema(&connection, None).unwrap();
        connection
            .execute_batch(
                "INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('old-session', 'project', '2026-01-01T00:00:00Z');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('old-session', 'Keep history', 'codex', 'codex', 'local',
                             'error', '2026-01-01T00:00:00Z');",
            )
            .unwrap();
        connection
            .execute(
                "INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                 VALUES ('old-session', 11, '2026-01-01T00:00:00Z', 'kept prompt')",
                [],
            )
            .unwrap();
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 76);
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        // Restore the previous table definition and migration ledger, retaining
        // a real row so the forward migration proves it copies existing data.
        connection
            .execute_batch(
                "DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away;
                 CREATE TABLE prompt_history_v76 (
                     history_id INTEGER PRIMARY KEY,
                     session_id TEXT NOT NULL REFERENCES session_contexts(session_id),
                     event_ordinal INTEGER NOT NULL CHECK(event_ordinal >= 0),
                     submitted_at TEXT NOT NULL,
                     text TEXT NOT NULL CHECK(length(trim(text)) > 0),
                     UNIQUE(session_id, event_ordinal)
                 ) STRICT;
                 INSERT INTO prompt_history_v76
                     SELECT history_id, session_id, event_ordinal, submitted_at, text
                     FROM prompt_history;
                 DROP TABLE prompt_history;
                 ALTER TABLE prompt_history_v76 RENAME TO prompt_history;
                 CREATE INDEX prompt_history_session_recent
                     ON prompt_history(session_id, history_id DESC);
                 CREATE INDEX prompt_history_recent ON prompt_history(history_id DESC);
                 ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;
                 ALTER TABLE session_turn_selections DROP COLUMN profile;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 77;
                 UPDATE schema_compatibility SET minimum_compatible_version = 74;
                 PRAGMA user_version = 76;",
            )
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);

        let migrated = open_writer(&path).unwrap();
        assert_eq!(
            read_schema_state(&migrated).unwrap().revision,
            SCHEMA_VERSION
        );
        let preserved: (i64, i64, String) = migrated
            .query_row(
                "SELECT history_id, event_ordinal, text FROM prompt_history",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .unwrap();
        assert_eq!(preserved, (1, 11, "kept prompt".into()));
        let ordinal_not_null: i64 = migrated
            .query_row(
                "SELECT \"notnull\" FROM pragma_table_info('prompt_history')
                 WHERE name = 'event_ordinal'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(ordinal_not_null, 0);
        let indexes: Vec<String> = migrated
            .prepare("PRAGMA index_list('prompt_history')")
            .unwrap()
            .query_map([], |row| row.get(1))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert!(indexes.contains(&"prompt_history_session_recent".into()));
        assert!(indexes.contains(&"prompt_history_recent".into()));
    }

    #[test]
    fn accounting_migration_preserves_usage_and_changes_its_deletion_owner() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("migration.sqlite");
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch(include_str!("legacy_v1.sql"))
            .unwrap();
        connection.execute_batch("INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('old-session','project','2026-01-01T00:00:00Z');
            INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
            VALUES ('old-session','Retain usage','codex','codex','local','error','2026-01-01T00:00:00Z');
            CREATE TRIGGER stop_before_accounting BEFORE INSERT ON schema_migrations WHEN NEW.version=67
            BEGIN SELECT RAISE(ABORT,'fixture boundary'); END;").unwrap();
        super::super::legacy_schema::migrate_to_baseline(&connection).unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch(
                "ROLLBACK; DROP TRIGGER stop_before_accounting;
            INSERT INTO session_turn_usage VALUES ('old-session','turn',7,1,'{\"command_id\":\"turn\",\"completed_ordinal\":7,\"completed_at_ms\":100,\"outcome\":{\"kind\":\"completed\",\"stop_reason\":\"EndTurn\"}}');
            INSERT INTO session_provider_cost VALUES ('old-session','{\"amount\":1}');",
            )
            .unwrap();
        drop(connection);
        let writer = open_writer(&path).unwrap();
        writer
            .execute("DELETE FROM sessions WHERE session_id='old-session'", [])
            .unwrap();
        for table in ["session_turn_usage", "session_provider_cost"] {
            assert_eq!(
                writer
                    .query_row(&format!("SELECT COUNT(*) FROM {table}"), [], |row| row
                        .get::<_, u64>(0))
                    .unwrap(),
                1
            );
        }
        let body: String = writer
            .query_row("SELECT body FROM session_turn_usage", [], |row| row.get(0))
            .unwrap();
        assert_eq!(deserialize_turn_outcome(&body).unwrap().command_id, "turn");
        assert!(
            !writer
                .prepare("PRAGMA foreign_key_check")
                .unwrap()
                .exists([])
                .unwrap()
        );
        assert_eq!(
            read_schema_state(&writer).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
    }

    fn checkpoint_archive_column(connection: &Connection, id: &str) -> PathBuf {
        let blob: Vec<u8> = connection
            .query_row(
                "SELECT archive_path FROM session_checkpoints WHERE session_id = ?1",
                [id],
                |row| row.get(0),
            )
            .unwrap();
        super::super::values::blob_to_path(&blob)
    }

    fn checkpoint_session(id: &str, archive: PathBuf) -> SessionRecord {
        let mut session = super::super::tests::session(id, "project");
        session.checkpoint = Some(Box::new(CheckpointMetadata {
            archive_path: archive,
            sha256: "a".repeat(64),
            created_at: "2026-11-25T00:00:00Z".into(),
            event_frontier: 3,
        }));
        session
    }

    // Integration: the fence is read before the schema is migrated. A fenced
    // store one revision behind this build is refused and left at that
    // revision, where a check after `verify_schema_once` would have migrated
    // it first. An unfenced store at the same revision upgrades and raises the
    // floor, so a build without the fence cannot open it.
    #[test]
    fn store_fence_refuses_before_migration_and_an_unfenced_store_raises_the_floor() {
        let directory = tempfile::tempdir().unwrap();
        let fenced = directory.path().join("fenced").join("mj.sqlite3");
        let unfenced = directory.path().join("unfenced").join("mj.sqlite3");
        for path in [&fenced, &unfenced] {
            save_session_to(path, &super::super::tests::session("kept", "project")).unwrap();
            stamp_schema_version(path, 161);
        }
        let previous = Connection::open(&fenced).unwrap();
        previous
            .execute_batch(
                "CREATE TABLE store_fence (
                     singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
                     destination TEXT NOT NULL,
                     fenced_at TEXT NOT NULL,
                     fenced_host TEXT NOT NULL,
                     fenced_data_dir BLOB NOT NULL,
                     note TEXT
                 ) STRICT;
                 INSERT INTO store_fence
                     VALUES (1, 'ssh://b', '2026-11-25T00:00:00Z', 'a', X'2f7372762f6d6a', NULL);",
            )
            .unwrap();
        drop(previous);

        let error = open_writer(&fenced).unwrap_err();
        let refusal = error
            .downcast_ref::<StoreFenced>()
            .expect("the refusal is a typed StoreFenced");
        assert_eq!(refusal.destination, "ssh://b");
        assert!(refusal.is_copy);
        let revision: i64 = Connection::open(&fenced)
            .unwrap()
            .query_row("PRAGMA user_version", [], |row| row.get(0))
            .unwrap();
        assert_eq!(revision, 161, "refused before migrating");
        // Readers still open a fenced store.
        assert!(read_store_fence_at(&fenced).unwrap().is_some());

        let upgraded = open_writer(&unfenced).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(161).is_err());
        assert!(
            super::super::store_fence::read_store_fence(&upgraded)
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn revision_160_relativizes_only_managed_checkpoint_archives_and_refuses_revision_159() {
        let directory = tempfile::tempdir().unwrap();
        // Writers store the lexical `data_dir().join("sessions")`, so the
        // store must not normalize the data directory it was opened with.
        fs::create_dir(directory.path().join("lexical")).unwrap();
        let data_dir = directory.path().join("lexical").join("..");
        let path = data_dir.join("mj.sqlite3");
        let sessions = data_dir.join("sessions");
        let external = std::env::temp_dir()
            .join("elsewhere")
            .join("external.hel.zip");
        let legacy = PathBuf::from("sessions").join("legacy.hel.zip");
        let nested = sessions.join("nested").join("deep.hel.zip");
        for (id, archive) in [
            ("managed", sessions.join("managed.hel.zip")),
            ("external", external.clone()),
            ("nested", nested.clone()),
            ("legacy", legacy.clone()),
            ("symlinked", sessions.join("symlinked.hel.zip")),
        ] {
            save_session_to(&path, &checkpoint_session(id, archive)).unwrap();
        }
        stamp_schema_version(&path, 159);
        // Revision 159 stored the raw absolute path for every row.
        let previous = Connection::open(&path).unwrap();
        previous
            .execute(
                "UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
                params![
                    "managed",
                    super::super::values::path_to_blob(&sessions.join("managed.hel.zip"))
                ],
            )
            .unwrap();
        // A revision-159 row written through a symlinked spelling of the data
        // directory misses the lexical match but names the same directory.
        #[cfg(unix)]
        {
            fs::create_dir_all(&sessions).unwrap();
            let alias = directory.path().join("alias");
            std::os::unix::fs::symlink(directory.path(), &alias).unwrap();
            previous
                .execute(
                    "UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
                    params![
                        "symlinked",
                        super::super::values::path_to_blob(
                            &alias.join("sessions").join("symlinked.hel.zip")
                        )
                    ],
                )
                .unwrap();
        }
        drop(previous);

        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert_eq!(
            checkpoint_archive_column(&upgraded, "symlinked"),
            PathBuf::from("symlinked.hel.zip")
        );
        assert!(state.ensure_supported_by(159).is_err());
        assert_eq!(
            checkpoint_archive_column(&upgraded, "managed"),
            PathBuf::from("managed.hel.zip")
        );
        assert_eq!(checkpoint_archive_column(&upgraded, "external"), external);
        assert_eq!(checkpoint_archive_column(&upgraded, "nested"), nested);
        let loaded = load_state_from(&path).unwrap();
        let archive = |id: &str| {
            loaded.sessions[id]
                .checkpoint
                .as_ref()
                .unwrap()
                .archive_path
                .clone()
        };
        assert_eq!(archive("managed"), sessions.join("managed.hel.zip"));
        assert_eq!(archive("external"), external);
        assert_eq!(archive("nested"), nested);
        // A legacy relative multi-component value loads as stored; it never
        // fails the whole state load. Resume rejects it for that session.
        assert_eq!(archive("legacy"), legacy);
    }

    #[test]
    fn copied_data_directory_resolves_and_swaps_managed_checkpoint_archives() {
        let first = tempfile::tempdir().unwrap();
        let first_db = first.path().join("mj.sqlite3");
        let archive = first.path().join("sessions").join("moved.hel.zip");
        save_session_to(&first_db, &checkpoint_session("moved", archive.clone())).unwrap();
        drop(open_writer(&first_db).unwrap());

        let second = tempfile::tempdir().unwrap();
        for entry in fs::read_dir(first.path()).unwrap() {
            let entry = entry.unwrap();
            if entry.file_type().unwrap().is_file() {
                fs::copy(entry.path(), second.path().join(entry.file_name())).unwrap();
            }
        }
        // The copy is opened through a non-normalized path, as a relative or
        // symlinked MJ_DATA_DIR would be.
        fs::create_dir(second.path().join("lexical")).unwrap();
        let second_data = second.path().join("lexical").join("..");
        let second_db = second_data.join("mj.sqlite3");
        let moved = load_state_from(&second_db).unwrap().sessions["moved"]
            .checkpoint
            .clone()
            .unwrap();
        assert_eq!(
            moved.archive_path,
            second_data.join("sessions").join("moved.hel.zip")
        );

        let mut replacement = (*moved).clone();
        replacement.archive_path = second_data.join("sessions").join("swapped.hel.zip");
        replacement.sha256 = "b".repeat(64);
        let mut connection = open_writer(&second_db).unwrap();
        assert!(
            super::super::sessions::replace_checkpoint_archive_if_current_on(
                &mut connection,
                "moved",
                &moved.archive_path,
                &moved.sha256,
                &replacement,
                &state_io::sessions_root_for(&second_db),
            )
            .unwrap()
        );
        assert_eq!(
            checkpoint_archive_column(&connection, "moved"),
            PathBuf::from("swapped.hel.zip")
        );
        // The original store still holds its own, unswapped row.
        assert_eq!(
            checkpoint_archive_column(&open_writer(&first_db).unwrap(), "moved"),
            PathBuf::from("moved.hel.zip")
        );
    }

    /// Revision 161 gives every local placement `local` and leaves SSH and
    /// legacy EC2 placements unknown for the daemon to fill, and raises the
    /// floor because older binaries rewrite `session_targets` without the
    /// column.
    #[test]
    fn revision_161_records_local_machines_and_leaves_remote_placements_unknown() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("machines.sqlite3");
        for id in ["local-bare", "local-podman", "ssh-podman", "ssh-bare"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        stamp_schema_version(&path, 160);
        let raw = Connection::open(&path).unwrap();
        for table in ["session_targets", "environment_workers"] {
            assert!(!legacy_schema::table_has_column(&raw, table, "machine_id").unwrap());
        }
        raw.execute_batch(
            "DELETE FROM environment_workers;
             DELETE FROM session_targets;
             INSERT INTO session_targets(session_id, kind, host, resource_id, workspace)
                 VALUES ('local-bare', 'local-bare', NULL, NULL, x'2f77'),
                        ('local-podman', 'local-podman', NULL, 'container-1', NULL),
                        ('ssh-podman', 'ssh-podman', 'builder.test', 'container-2', NULL),
                        ('ssh-bare', 'ssh-bare', 'builder.test', NULL, x'2f77');
             INSERT INTO environments(environment_id, owner_session_id, phase, placement_json)
                 VALUES ('environment', 'local-bare', 'active', '{}');
             INSERT INTO environment_workers(lease_id, environment_id, worker_session_id, kind, host, resource_id, workspace, target_template_id)
                 VALUES ('lease-local', 'environment', 'local-bare', 'local-docker', NULL, 'container-3', NULL, 'docker'),
                        ('lease-ssh', 'environment', 'ssh-podman', 'ssh-podman', 'builder.test', 'container-2', NULL, 'podman');",
        )
        .unwrap();
        drop(raw);
        forget_verified_schema(&path);

        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(160).is_err());
        let machines = |table: &str, key: &str| -> Vec<(String, Option<String>)> {
            let mut statement = connection
                .prepare(&format!(
                    "SELECT {key}, machine_id FROM {table} ORDER BY {key}"
                ))
                .unwrap();
            statement
                .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
                .unwrap()
                .collect::<rusqlite::Result<_>>()
                .unwrap()
        };
        let local = Some("local".to_owned());
        assert_eq!(
            machines("session_targets", "session_id"),
            [
                ("local-bare".to_owned(), local.clone()),
                ("local-podman".to_owned(), local.clone()),
                ("ssh-bare".to_owned(), None),
                ("ssh-podman".to_owned(), None),
            ]
        );
        assert_eq!(
            machines("environment_workers", "lease_id"),
            [
                ("lease-local".to_owned(), local),
                ("lease-ssh".to_owned(), None)
            ]
        );
    }

    /// Revision 188 is breaking: a revision-187 daemon is refused, and the new
    /// table leaves existing rows alone.
    #[test]
    fn revision_188_adds_github_query_state_beside_existing_watch_rows() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("owner", "project")).unwrap();
        let seeded = Connection::open(&path).unwrap();
        seeded
            .execute_batch(
                "INSERT INTO github_seen_items(owner, repo, number, kind, title, url, author, body, created_at, updated_at)
                     VALUES ('acme', 'repo', 7, 'issue', 'kept', 'https://example.com/7', 'alice', 'body', 'c', 'u');",
            )
            .unwrap();
        drop(seeded);
        stamp_schema_version(&path, CLOSE_KIND_REVISION);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(WINDOWS_SSH_TARGET_REVISION)
                .is_err()
        );
        let title: String = connection
            .query_row(
                "SELECT title FROM github_seen_items WHERE number = 7",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(title, "kept");
        assert_eq!(
            connection
                .query_row(
                    "SELECT count(*) FROM github_query_subscriptions",
                    [],
                    |row| { row.get::<_, i64>(0) }
                )
                .unwrap(),
            0
        );
        // The session-removal triggers carry the new rows away with the session.
        connection
            .execute(
                "INSERT INTO github_query_subscriptions(session_id, owner, repo, follow, clear_ordinal, created_at, query)
                 VALUES ('owner', 'acme', 'repo', 0, 0, 'c', 'repo:acme/repo')",
                [],
            )
            .unwrap();
        connection
            .execute(
                "INSERT INTO github_query_cancellations(session_id, subscription_id) VALUES ('owner', 9)",
                [],
            )
            .unwrap();
        connection
            .execute(
                "INSERT INTO github_query_requests(session_id, request_id, subscription_id) VALUES ('owner', 'r', 9)",
                [],
            )
            .unwrap();
        connection
            .execute("DELETE FROM sessions WHERE session_id = 'owner'", [])
            .unwrap();
        for table in [
            "github_query_subscriptions",
            "github_query_cancellations",
            "github_query_requests",
        ] {
            let rows: i64 = connection
                .query_row(&format!("SELECT count(*) FROM {table}"), [], |row| {
                    row.get(0)
                })
                .unwrap();
            assert_eq!(rows, 0, "{table}");
        }
    }

    #[test]
    fn revision_184_interrupt_consent_round_trips_and_refuses_revision_183() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("history", "project")).unwrap();
        stamp_schema_version(&path, NATIVE_CONVERSATION_LOG_REVISION);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(NATIVE_CONVERSATION_LOG_REVISION)
                .is_err()
        );
        let consent = mj_core::suspend_consent::SuspendConsent {
            interrupt: true,
            ..Default::default()
        };
        connection
            .execute(
                "UPDATE sessions SET closing_consent = ?1 WHERE session_id = 'history'",
                [serde_json::to_string(&consent).unwrap()],
            )
            .unwrap();
        let json: String = connection
            .query_row(
                "SELECT closing_consent FROM sessions WHERE session_id = 'history'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(
            serde_json::from_str::<mj_core::suspend_consent::SuspendConsent>(&json).unwrap(),
            consent
        );
    }

    #[test]
    fn revision_159_history_only_consent_round_trips_and_refuses_revision_158() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("history", "project")).unwrap();
        stamp_schema_version(&path, 158);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(158).is_err());
        let consent = mj_core::suspend_consent::SuspendConsent {
            history_only: true,
            ..Default::default()
        };
        connection
            .execute(
                "UPDATE sessions SET closing_consent = ?1 WHERE session_id = 'history'",
                [serde_json::to_string(&consent).unwrap()],
            )
            .unwrap();
        let json: String = connection
            .query_row(
                "SELECT closing_consent FROM sessions WHERE session_id = 'history'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(
            serde_json::from_str::<mj_core::suspend_consent::SuspendConsent>(&json).unwrap(),
            consent
        );
    }

    #[test]
    fn revision_158_retired_login_authority_is_compatible_and_cascades() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("source", "project")).unwrap();
        stamp_schema_version(&path, 157);
        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(158).is_err());
        upgraded.execute("INSERT INTO pending_retired_logins VALUES ('source','move','profile','codex','store')", []).unwrap();
        // New harness identifiers never require rebuilding this table.
        upgraded.execute("INSERT INTO pending_retired_logins VALUES ('source','future','profile','future-harness','store')", []).unwrap();
        assert!(upgraded.execute("INSERT INTO pending_retired_logins VALUES ('missing','move','profile','codex','store')", []).is_err());
        assert!(upgraded.execute("INSERT INTO pending_retired_logins VALUES ('source',' ','profile','codex','store')", []).is_err());
        upgraded
            .execute("DELETE FROM sessions WHERE session_id='source'", [])
            .unwrap();
        assert_eq!(
            upgraded
                .query_row("SELECT count(*) FROM pending_retired_logins", [], |row| row
                    .get::<_, i64>(0))
                .unwrap(),
            0
        );
    }

    #[test]
    fn revision_156_adds_ec2_move_grants_region_and_profile_and_refuses_revision_155() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("grants", "project")).unwrap();
        stamp_schema_version(&path, 155);
        let previous = Connection::open(&path).unwrap();
        for column in ["region", "aws_profile"] {
            assert!(
                !legacy_schema::table_has_column(&previous, "ec2_move_grants", column).unwrap()
            );
        }
        previous
            .execute(
                "INSERT INTO ec2_move_grants(
                     security_group_id, cidr_ip, port, state, users_json, absent_checks,
                     attempt_id, updated_at
                 ) VALUES ('sg-old', '203.0.113.7/32', 22, 'active', '[\"move\"]', 0, 1,
                           '2026-11-24T00:00:00Z')",
                [],
            )
            .unwrap();
        read_schema_state(&previous)
            .unwrap()
            .ensure_supported_by(155)
            .unwrap();
        drop(previous);

        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert!(matches!(
            state
                .ensure_supported_by(155)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        for column in ["region", "aws_profile"] {
            assert!(legacy_schema::table_has_column(&upgraded, "ec2_move_grants", column).unwrap());
        }
        let preserved: (String, Option<String>, Option<String>) = upgraded
            .query_row(
                "SELECT security_group_id, region, aws_profile FROM ec2_move_grants",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .unwrap();
        assert_eq!(preserved, ("sg-old".into(), None, None));
    }

    #[test]
    fn revision_157_scrubs_reviewer_environment_catalogs_pathless_checkouts_and_refuses_revision_156()
     {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let (_, child) = super::super::tests::subagent_pair(&path);
        let discoveries = |connection: &Connection| -> i64 {
            connection
                .query_row(
                    "SELECT count(*) FROM project_discovery_changes",
                    [],
                    |row| row.get(0),
                )
                .unwrap()
        };
        // A reviewer launch as revision 156 recorded it: with the profile's
        // resolved environment, which may hold a secret.
        let connection = Connection::open(&path).unwrap();
        let json: String = connection
            .query_row(
                "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
                [&child.id],
                |row| row.get(0),
            )
            .unwrap();
        let mut record: mj_core::subagent::SubagentRecord = serde_json::from_str(&json).unwrap();
        record.reviewer_launch = Some(mj_core::worker_launch::ReviewerLaunchConfig {
            role: mj_core::worker_launch::ReviewChildRole::Reviewer,
            profile_id: "reviewer".into(),
            harness: mj_core::config::HarnessKind::Codex,
            bridge_command: "review-bridge".into(),
            bridge_args: vec![],
            environment: Default::default(),
            excluded_environment: vec![],
            execution_policy: mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            model: None,
            effort: None,
            fast_mode: None,
            generation: 0,
            mcp_servers: vec![],
        });
        connection
            .execute(
                "UPDATE subagent_sessions
                    SET record_json=json_insert(?2,'$.reviewer_launch.environment',
                                                json('{\"API_KEY\":\"sk-secret-value\"}'))
                  WHERE child_session_id=?1",
                params![child.id, serde_json::to_string(&record).unwrap()],
            )
            .unwrap();
        drop(connection);
        stamp_schema_version(&path, 156);
        let previous = Connection::open(&path).unwrap();
        previous
            .execute_batch(
                "DROP TRIGGER project_discovery_insert;
                 DROP TRIGGER project_discovery_update;
                 CREATE TRIGGER project_discovery_insert AFTER INSERT ON sessions
                    WHEN NEW.project_directory IS NOT NULL BEGIN
                        INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                        VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                    END;
                 CREATE TRIGGER project_discovery_update AFTER UPDATE OF project_directory,managed_worktree,target_template_id ON sessions
                    WHEN NEW.project_directory IS NOT NULL AND
                        (NEW.project_directory IS NOT OLD.project_directory
                        OR NEW.managed_worktree IS NOT OLD.managed_worktree
                        OR NEW.target_template_id IS NOT OLD.target_template_id) BEGIN
                        INSERT INTO project_discovery_changes(session_id,directory,managed_worktree,target_template_id)
                        VALUES(NEW.session_id,NEW.project_directory,NEW.managed_worktree,NEW.target_template_id);
                    END;",
            )
            .unwrap();
        read_schema_state(&previous)
            .unwrap()
            .ensure_supported_by(156)
            .unwrap();
        // Revision 156 ignores a managed checkout that records no path.
        let before = discoveries(&previous);
        previous
            .execute(
                "UPDATE sessions SET managed_worktree='{}' WHERE session_id=?1",
                [&child.id],
            )
            .unwrap();
        assert_eq!(discoveries(&previous), before);
        previous
            .execute(
                "UPDATE sessions SET managed_worktree=NULL WHERE session_id=?1",
                [&child.id],
            )
            .unwrap();
        drop(previous);

        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert!(matches!(
            state
                .ensure_supported_by(156)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        let (environment, profile): (Option<String>, String) = upgraded
            .query_row(
                "SELECT json_type(record_json,'$.reviewer_launch.environment'),
                        json_extract(record_json,'$.reviewer_launch.profile_id')
                   FROM subagent_sessions WHERE child_session_id=?1",
                [&child.id],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .unwrap();
        assert_eq!((environment, profile.as_str()), (None, "reviewer"));
        // The secret is gone from the files too, not only from the row: the
        // page that held it is zeroed and the log frames with its earlier
        // image are truncated.
        for suffix in ["", "-wal"] {
            let bytes = std::fs::read(format!("{}{suffix}", path.display())).unwrap_or_default();
            assert!(
                !bytes
                    .windows(b"sk-secret-value".len())
                    .any(|window| window == b"sk-secret-value"),
                "the reviewer secret survives in the {suffix:?} file"
            );
        }
        // The store held sessions, so the daemon repairs its recorded runtimes
        // once; a store created at this revision has nothing to repair.
        let pending = |connection: &Connection| -> i64 {
            connection
                .query_row(
                    "SELECT count(*) FROM target_secret_scrub_pending",
                    [],
                    |row| row.get(0),
                )
                .unwrap()
        };
        assert_eq!(pending(&upgraded), 1);
        let fresh = open_writer(&directory.path().join("fresh.sqlite3")).unwrap();
        assert_eq!(pending(&fresh), 0);
        assert!(
            load_state_from(&path)
                .unwrap()
                .subagents
                .contains_key(&child.id)
        );

        // A managed checkout stores no project directory: its path derives
        // from the descriptor, and the new triggers still queue it.
        let mut managed = super::super::tests::session("managed", "project");
        let source = PathBuf::from("/srv/project");
        managed.project_directory = None;
        managed.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
            kind: mj_core::state::ManagedCheckoutKind::Clone,
            source_project_directory: source.join("app"),
            source_repository: source.clone(),
            worktree_root: source.join(".mj/clones/managed"),
            branch: "main".into(),
            target: mj_core::state::ManagedWorktreeTarget::Local,
            base_commit: None,
        }));
        let queued = discoveries(&upgraded);
        save_session_to(&path, &managed).unwrap();
        assert_eq!(discoveries(&upgraded), queued + 1);
        let directory: Option<Vec<u8>> = upgraded
            .query_row(
                "SELECT directory FROM project_discovery_changes ORDER BY sequence DESC LIMIT 1",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(directory, None);
        let loaded = state_io::load_session_with(
            &upgraded,
            "managed",
            &crate::database::state_io::configured_sessions_root(),
        )
        .unwrap()
        .unwrap();
        assert_eq!(loaded.project_directory, None);
        assert_eq!(
            loaded.checkout().project_directory().as_deref(),
            Some(source.join(".mj/clones/managed/app").as_path())
        );
        upgraded
            .execute(
                "UPDATE sessions SET managed_worktree='{}' WHERE session_id=?1",
                [&child.id],
            )
            .unwrap();
        assert_eq!(discoveries(&upgraded), queued + 2);
    }

    #[test]
    fn revision_155_persists_staged_aws_profile_and_refuses_revision_154() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let mut session = super::super::tests::session("pinned", "project");
        save_session_to(&path, &session).unwrap();
        stamp_schema_version(&path, 154);
        let previous = Connection::open(&path).unwrap();
        previous
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN staged_aws_profile;
                            ALTER TABLE worker_restart_intents DROP COLUMN staged_aws_profile;",
            )
            .unwrap();
        read_schema_state(&previous)
            .unwrap()
            .ensure_supported_by(154)
            .unwrap();
        assert!(
            !legacy_schema::table_has_column(&previous, "sessions", "staged_aws_profile").unwrap()
        );
        assert!(
            !legacy_schema::table_has_column(
                &previous,
                "worker_restart_intents",
                "staged_aws_profile"
            )
            .unwrap()
        );
        drop(previous);

        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert!(matches!(
            state
                .ensure_supported_by(154)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        let load = || {
            state_io::load_session_with(
                &upgraded,
                &session.id,
                &crate::database::state_io::configured_sessions_root(),
            )
            .unwrap()
            .unwrap()
            .staged_aws_profile
        };
        assert_eq!(load(), None);
        session.staged_aws_profile = Some("team".into());
        save_session_to(&path, &session).unwrap();
        assert_eq!(load().as_deref(), Some("team"));
    }

    #[test]
    fn revision_153_backfills_transcript_metadata_and_refuses_revision_152() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        save_session_to(&path, &super::super::tests::session("details", "project")).unwrap();
        stamp_schema_version(&path, 152);
        let previous = Connection::open(&path).unwrap();
        let before = read_schema_state(&previous).unwrap();
        assert_eq!(before.revision, 152);
        assert_eq!(before.minimum_compatible, Some(152));
        before.ensure_supported_by(152).unwrap();
        let oversized_tool = format!(
            r#"{{"kind":"tool","call":{{"status":"completed","rawOutput":"{}"}}}}"#,
            "x".repeat(96 * 1024)
        );
        let cases: [(&str, Option<i64>, &str, bool); 12] = [
            (
                r#"{"kind":"agent","chunks":[],"streaming":true}"#,
                Some(10),
                "agent",
                false,
            ),
            (
                r#"{"kind":"agent","chunks":[],"streaming":false}"#,
                Some(11),
                "agent",
                true,
            ),
            (
                r#"{"kind":"thought","chunks":[],"streaming":true}"#,
                None,
                "thought",
                false,
            ),
            (
                r#"{"kind":"tool","call":{"status":"in_progress"}}"#,
                None,
                "tool",
                false,
            ),
            (r#"{"kind":"tool","call":{}}"#, None, "tool", false),
            (r#"{"kind":"tool"}"#, None, "tool", false),
            (
                r#"{"kind":"tool","call":{"status":null}}"#,
                None,
                "tool",
                false,
            ),
            (
                r#"{"kind":"tool","call":{"status":"completed"}}"#,
                None,
                "tool",
                true,
            ),
            (oversized_tool.as_str(), Some(20), "tool", true),
            (
                r#"{"kind":"terminal_output","record":{}}"#,
                None,
                "terminal_output",
                true,
            ),
            ("not-json", None, "", true),
            (r#"["not","an","object"]"#, None, "", true),
        ];
        for (position, (json, ordinal, _, _)) in (1_i64..).zip(cases) {
            previous
                .execute(
                    "INSERT INTO materialized_transcript_items(
                     session_id, stable_id, position, latest_content_event_ordinal,
                     created_at_ms, last_changed_at_ms, body_json
                 ) VALUES ('details', ?1, ?2, ?3, 1, 1, ?4)",
                    params![position.to_string(), position, ordinal, json],
                )
                .unwrap();
        }
        drop(previous);
        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(matches!(
            state
                .ensure_supported_by(152)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        for (position, (json, ordinal, kind, settled)) in (1_i64..).zip(cases) {
            let stored = upgraded.query_row(
                "SELECT body_json, item_kind, settled, update_ordinal, detail_offset, detail_len
                 FROM materialized_transcript_items WHERE session_id = 'details' AND position = ?1",
                [position],
                |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?,
                          row.get::<_, bool>(2)?, row.get::<_, i64>(3)?,
                          row.get::<_, Option<i64>>(4)?, row.get::<_, Option<i64>>(5)?)),
            ).unwrap();
            assert_eq!(
                stored,
                (
                    json.to_owned(),
                    kind.to_owned(),
                    settled,
                    ordinal.unwrap_or(position),
                    None,
                    None
                )
            );
        }
    }

    #[test]
    fn revision_154_only_retires_exact_duplicate_legacy_drafts() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        for id in ["untouched", "cleared", "saved", "deleted"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        stamp_schema_version(&path, 153);
        let previous = Connection::open(&path).unwrap();
        previous
            .execute_batch(
                "DELETE FROM sessions WHERE session_id = 'deleted';
             INSERT INTO detached_drafts
                (draft_id, workspace_id, session_id, source, saved_at, text, revision, recovered_at)
             VALUES
                ('orphan', 'default', 'deleted', 'terminal', '01', 'lost', NULL, NULL),
                ('cleared-legacy', 'default', 'cleared', 'terminal', '01', 'old', NULL, NULL),
                ('cleared-marker', 'default', 'cleared', 'terminal', '02', '', 3, NULL),
                ('saved-legacy', 'default', 'saved', 'terminal', '01', 'old', NULL, NULL),
                ('saved-draft', 'default', 'saved', 'terminal', '02', 'current', 2, NULL),
                ('saved-copy', 'default', 'saved', 'other terminal', '03', 'current', NULL, NULL),
                ('hidden-draft', 'default', 'saved', 'hidden terminal', '02', 'hidden', 1, '03'),
                ('hidden-legacy', 'default', 'saved', 'legacy terminal', '01', 'hidden', NULL, NULL),
                ('untouched', 'default', 'untouched', 'terminal', '02', 'unique', NULL, NULL),
                ('dup-by-time', 'default', NULL, 'terminal', '01', 'dup', NULL, NULL),
                ('dup-a', 'default', NULL, 'terminal', '02', 'dup', NULL, NULL),
                ('dup-z', 'default', NULL, 'another terminal', '02', 'dup', NULL, NULL),
                ('recovered', 'default', 'deleted', 'terminal', '01', 'old', NULL, '02');",
            )
            .unwrap();
        drop(previous);
        let upgraded = open_writer(&path).unwrap();
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        state
            .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
            .unwrap();
        let mut statement = upgraded
            .prepare("SELECT draft_id FROM detached_drafts ORDER BY draft_id")
            .unwrap();
        let remaining = statement
            .query_map([], |row| row.get::<_, String>(0))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(
            remaining,
            [
                "cleared-legacy",
                "cleared-marker",
                "dup-z",
                "hidden-draft",
                "hidden-legacy",
                "orphan",
                "recovered",
                "saved-draft",
                "saved-legacy",
                "untouched"
            ]
        );
    }

    fn restore_v162_targets(connection: &Connection) {
        if !legacy_schema::table_has_column(connection, "session_targets", "data_root").unwrap() {
            return;
        }
        connection.execute_batch("PRAGMA foreign_keys=OFF;
            CREATE TABLE session_targets_old (
                session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
                kind TEXT NOT NULL CHECK(kind IN ('local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro')),
                host TEXT,resource_id TEXT,address TEXT,workspace BLOB,worker_id TEXT,workspace_storage TEXT,borrowed_from TEXT,machine_id TEXT,
                CHECK((kind='local-bare' AND workspace IS NOT NULL AND host IS NULL AND resource_id IS NULL AND address IS NULL AND worker_id IS NULL)
                OR (kind IN ('local-podman','local-docker','apple-container') AND resource_id IS NOT NULL AND host IS NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL)
                OR (kind='aws-ec2' AND resource_id IS NOT NULL AND host IS NULL AND workspace IS NULL AND worker_id IS NULL)
                OR (kind='ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL AND resource_id IS NULL AND address IS NULL)
                OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL AND address IS NULL AND workspace IS NULL AND worker_id IS NULL))) STRICT;
            INSERT INTO session_targets_old SELECT session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,machine_id FROM session_targets;
            DROP TABLE session_targets; ALTER TABLE session_targets_old RENAME TO session_targets;
            CREATE TABLE environment_workers_old (
                lease_id TEXT PRIMARY KEY,environment_id TEXT NOT NULL REFERENCES environments(environment_id) ON DELETE CASCADE,
                worker_session_id TEXT NOT NULL,kind TEXT NOT NULL CHECK(kind IN ('local-bare','local-podman','local-docker','apple-container','aws-ec2','ssh-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro')),
                host TEXT,resource_id TEXT,address TEXT,workspace BLOB,worker_id TEXT,workspace_storage TEXT,borrowed_from TEXT,
                target_template_id TEXT NOT NULL,runtime_json TEXT CHECK(runtime_json IS NULL OR json_valid(runtime_json)),machine_id TEXT,
                CHECK((kind='local-bare' AND workspace IS NOT NULL) OR (kind='ssh-bare' AND host IS NOT NULL AND workspace IS NOT NULL)
                OR (kind IN ('local-podman','local-docker','apple-container','aws-ec2') AND resource_id IS NOT NULL)
                OR (kind IN ('ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro') AND host IS NOT NULL AND resource_id IS NOT NULL))) STRICT;
            INSERT INTO environment_workers_old SELECT lease_id,environment_id,worker_session_id,kind,host,resource_id,address,workspace,worker_id,workspace_storage,borrowed_from,target_template_id,runtime_json,machine_id FROM environment_workers;
            DROP TABLE environment_workers; ALTER TABLE environment_workers_old RENAME TO environment_workers;
            CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);
            CREATE INDEX environment_workers_environment ON environment_workers(environment_id, worker_session_id, lease_id);
            PRAGMA foreign_keys=ON;").unwrap();
    }

    /// Rewrites a store's recorded schema version the way another build's
    /// migration ladder would, and forgets that this process verified it.
    fn stamp_schema_version(path: &Path, version: i64) {
        if version > SCHEMA_VERSION {
            advance_test_schema(path, version, version);
            return;
        }
        let connection = Connection::open(path).unwrap();
        if version < GITHUB_QUERY_REVISION {
            restore_pre188_github_query(&connection);
        }
        if version < CLOSE_KIND_REVISION {
            restore_pre186_close_kind(&connection);
        }
        if version < COMMAND_RESULTS_REVISION {
            restore_pre185_materialized_sessions(&connection);
        }
        if version < 168 {
            connection.execute_batch("DROP TABLE IF EXISTS mailbox_delivery_state; DROP TABLE IF EXISTS subagent_turn_handbacks;").unwrap();
        }
        if (85..167).contains(&version) {
            restore_github_v166_schema(&connection);
        }
        // A pre-165 store mirrors report directories with these triggers.
        if version < 165
            && legacy_schema::table_has_column(&connection, "subagent_handbacks", "report_dir")
                .unwrap()
            && legacy_schema::table_has_column(&connection, "environment_reports", "report_dir")
                .unwrap()
        {
            connection
                .execute_batch(
                    "CREATE TRIGGER IF NOT EXISTS environment_report_registered
                     AFTER INSERT ON subagent_handbacks
                     WHEN NEW.report_dir IS NOT NULL BEGIN
                         INSERT OR IGNORE INTO environment_reports
                             SELECT environment_id,NEW.child_session_id,NEW.report_dir
                               FROM environment_bindings WHERE session_id=NEW.child_session_id;
                     END;
                     CREATE TRIGGER IF NOT EXISTS environment_report_updated
                     AFTER UPDATE OF report_dir ON subagent_handbacks
                     WHEN NEW.report_dir IS NOT NULL BEGIN
                         INSERT OR IGNORE INTO environment_reports
                             SELECT environment_id,NEW.child_session_id,NEW.report_dir
                               FROM environment_bindings WHERE session_id=NEW.child_session_id;
                     END;",
                )
                .unwrap();
        }
        if version < 164 {
            connection
                .execute_batch("DROP TABLE IF EXISTS session_memory_keys;")
                .unwrap();
        }
        if version < 163 {
            restore_v162_targets(&connection);
        }
        if version < 162 {
            connection
                .execute_batch("DROP TABLE IF EXISTS store_fence;")
                .unwrap();
        }
        if version < 161 {
            for table in ["session_targets", "environment_workers"] {
                if legacy_schema::table_has_column(&connection, table, "machine_id").unwrap() {
                    connection
                        .execute_batch(&format!("ALTER TABLE {table} DROP COLUMN machine_id;"))
                        .unwrap();
                }
            }
        }
        if version < 158 {
            connection
                .execute_batch("DROP TABLE IF EXISTS pending_retired_logins;")
                .unwrap();
        }
        if version < 157 {
            connection
                .execute_batch("DROP TABLE IF EXISTS target_secret_scrub_pending;")
                .unwrap();
        }
        if version < 156 {
            for column in ["region", "aws_profile"] {
                if legacy_schema::table_has_column(&connection, "ec2_move_grants", column).unwrap()
                {
                    connection
                        .execute_batch(&format!(
                            "ALTER TABLE ec2_move_grants DROP COLUMN {column};"
                        ))
                        .unwrap();
                }
            }
        }
        if version < 153 {
            restore_github_v166_schema(&connection);
            restore_pre153_transcript_layout(&connection);
        }
        if version < 146 {
            for (table, column) in [
                ("session_turn_selections", "category"),
                ("subagent_accounting", "category"),
            ] {
                if legacy_schema::table_has_column(&connection, table, column).unwrap() {
                    connection
                        .execute_batch(&format!("ALTER TABLE {table} DROP COLUMN {column};"))
                        .unwrap();
                }
            }
        }
        if version < 145 {
            super::restore_pre145_review_columns(&connection);
        }
        if version < 137 {
            connection
                .execute_batch(
                    "DROP TRIGGER IF EXISTS review_reports_session_destroyed;
                     DROP TABLE IF EXISTS review_reports;",
                )
                .unwrap();
        }
        if version < 135 {
            connection.execute_batch("DROP TRIGGER IF EXISTS subagent_accounting_kind_insert; DROP TRIGGER IF EXISTS subagent_accounting_kind_update;").unwrap();
            if legacy_schema::table_has_column(&connection, "subagent_accounting", "kind").unwrap()
            {
                connection
                    .execute_batch("ALTER TABLE subagent_accounting DROP COLUMN kind;")
                    .unwrap();
            }
        }
        if version < 134 {
            connection
                .execute_batch("DROP TABLE IF EXISTS session_create_intents;")
                .unwrap();
        }
        if version < 133
            && legacy_schema::table_has_column(
                &connection,
                "session_moves",
                "close_requested_operation_id",
            )
            .unwrap()
        {
            connection.execute_batch("DROP TRIGGER IF EXISTS invalidate_move_close_intent; ALTER TABLE session_moves DROP COLUMN close_requested_operation_id;").unwrap();
        }
        if version < 132 {
            for column in ["container_cpus", "container_memory"] {
                if !legacy_schema::table_has_column(&connection, "sessions", column).unwrap() {
                    connection
                        .execute_batch(&format!("ALTER TABLE sessions ADD COLUMN {column} TEXT;"))
                        .unwrap();
                }
            }
        }
        if version < 131
            && legacy_schema::table_has_column(&connection, "sessions", "dismissed_failure_json")
                .unwrap()
        {
            connection.execute_batch("DROP TRIGGER IF EXISTS clear_dismissed_failure; ALTER TABLE sessions DROP COLUMN dismissed_failure_json; ALTER TABLE sessions DROP COLUMN failure_generation;").unwrap();
        }
        if version < 129
            && legacy_schema::table_has_column(&connection, "sessions", "notifications_ignored")
                .unwrap()
        {
            connection
                .execute_batch("ALTER TABLE sessions DROP COLUMN notifications_ignored;")
                .unwrap();
        }
        if version < 122 {
            drop_environment_schema(&connection);
        }
        if version < 111 {
            connection
                .execute_batch(
                    "ALTER TABLE sessions DROP COLUMN oracle_choice;
                ALTER TABLE sessions DROP COLUMN oracle;
                DROP TABLE IF EXISTS oracle_preference;",
                )
                .unwrap();
        }
        if version < 86 {
            connection
                .execute_batch("DROP TABLE IF EXISTS mailbox_reset_frontiers;")
                .unwrap();
        }
        if version < 67 {
            connection.execute_batch("DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET;").unwrap();
        }
        if version < 85 {
            restore_github_v84_schema(&connection);
        }
        if version < 99 {
            connection.execute_batch("DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away;").unwrap();
            if legacy_schema::table_has_column(
                &connection,
                "materialized_sessions",
                "operator_away_event_frontier",
            )
            .unwrap()
            {
                connection.execute_batch("ALTER TABLE materialized_sessions DROP COLUMN operator_away_event_frontier;").unwrap();
            }
        }
        if version < 100 {
            connection
                .execute_batch("DROP TRIGGER IF EXISTS startup_steps_session_deleted;")
                .unwrap();
        }
        if version < 101 {
            restore_pre101_subagent_preference(&connection);
        }
        if version < 102 {
            connection
                .execute_batch("ALTER TABLE session_restart_intents DROP COLUMN handoff_json;")
                .unwrap();
        }
        if version < 103 {
            connection
                .execute_batch("DROP TABLE IF EXISTS quota_history;")
                .unwrap();
        }
        restore_review_state_schema(&connection, version);
        // Historical fixtures must remove columns introduced by later revisions.
        if version < 94
            && legacy_schema::table_has_column(
                &connection,
                "materialized_sessions",
                "input_required_event_frontier",
            )
            .unwrap()
        {
            connection
                .execute_batch(
                    "ALTER TABLE materialized_sessions DROP COLUMN input_required_event_frontier;",
                )
                .unwrap();
        }
        if version < 89
            && legacy_schema::table_has_column(&connection, "session_restart_intents", "automatic")
                .unwrap()
        {
            connection
                .execute_batch("ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;")
                .unwrap();
        }
        if version < 91
            && legacy_schema::table_has_column(
                &connection,
                "session_restart_intents",
                "container_upgrade_json",
            )
            .unwrap()
        {
            connection
                .execute_batch(
                    "ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json;",
                )
                .unwrap();
        }
        if version < 84
            && legacy_schema::table_has_column(
                &connection,
                "subagent_sessions",
                "notification_epoch",
            )
            .unwrap()
        {
            connection
                .execute_batch("ALTER TABLE subagent_sessions DROP COLUMN notification_epoch;")
                .unwrap();
        }
        if version < 76
            && legacy_schema::table_has_column(&connection, "mailbox_outbox", "failure").unwrap()
        {
            connection
                .execute_batch("ALTER TABLE mailbox_outbox DROP COLUMN failure;")
                .unwrap();
        }
        if version < 93
            && legacy_schema::table_has_column(&connection, "session_turn_selections", "profile")
                .unwrap()
        {
            connection
                .execute_batch("ALTER TABLE session_turn_selections DROP COLUMN profile;")
                .unwrap();
        }
        connection
            .execute_batch(&format!("PRAGMA user_version = {version};"))
            .unwrap();
        connection
            .execute(
                "DELETE FROM schema_migrations WHERE version > ?1",
                [version],
            )
            .unwrap();
        if version >= COMPATIBILITY_METADATA_VERSION {
            connection.execute("UPDATE schema_compatibility SET minimum_compatible_version=min(minimum_compatible_version, ?1)", [version]).unwrap();
        }
        // Rewinding before the brief-writer fence restores the historical
        // floor, including compatible revisions 133 through 135.
        if (132..136).contains(&version) {
            connection.execute("UPDATE schema_compatibility SET minimum_compatible_version=132 WHERE singleton=1", []).unwrap();
        }
        if (137..142).contains(&version) {
            connection.execute("UPDATE schema_compatibility SET minimum_compatible_version=137 WHERE singleton=1", []).unwrap();
        }
        if version == 30 {
            connection
                .execute(
                    "UPDATE schema_compatibility SET minimum_compatible_version = 30 WHERE singleton = 1",
                    [],
                )
                .unwrap();
        }
        if matches!(version, 69 | 70) {
            connection.execute(
                "UPDATE schema_compatibility SET minimum_compatible_version=69 WHERE singleton=1", [],
            ).unwrap();
        }
        drop(connection);
        forget_verified_schema(path);
    }

    /// Revision 146 adds nullable category columns without moving the floor.
    /// Rows written at 145 stay, with category NULL. A new registration and
    /// its turn selection record the category, a session with no accounting
    /// row is `primary`, and a named insert or update that omits the column
    /// leaves an existing value alone.
    #[test]
    fn category_column_migration_preserves_rows_and_records_new_categories() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("category.sqlite3");
        let parent = super::super::tests::session("parent", "project");
        let old_child = super::super::tests::session("old-child", "project");
        let new_child = super::super::tests::session("new-child", "project");
        let top = super::super::tests::session("top", "project");
        let legacy_writer = super::super::tests::session("legacy-writer", "project");
        for session in [&parent, &old_child, &new_child, &top, &legacy_writer] {
            save_session_to(&path, session).unwrap();
        }
        stamp_schema_version(&path, 149);

        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch(
                "INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name)
                     VALUES ('old-child', 'parent', 'legacy task');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('old-child', 'legacy-turn', 'claude-opus', 'high');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('top', 'legacy-top', 'gpt-6', 'medium');",
            )
            .unwrap();
        drop(connection);

        let connection = open(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let migrated: i64 = connection
            .query_row(
                "SELECT count(*) FROM schema_migrations WHERE version = 150",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(migrated, 1);

        let category = |sql: &str| -> Option<String> {
            connection.query_row(sql, [], |row| row.get(0)).unwrap()
        };
        assert_eq!(
            category("SELECT category FROM subagent_accounting WHERE child_session_id='old-child'"),
            None,
            "a row written before the column exists stays NULL"
        );
        assert_eq!(
            category(
                "SELECT task_name FROM subagent_accounting WHERE child_session_id='old-child'"
            )
            .as_deref(),
            Some("legacy task")
        );
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='legacy-turn'"
            ),
            None
        );
        assert_eq!(
            category(
                "SELECT model FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='legacy-turn'"
            )
            .as_deref(),
            Some("claude-opus")
        );

        let relation = mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: new_child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "subtle probe".into(),
            profile_id: "codex".into(),
            model: Some("claude-opus-5-5".into()),
            effort: Some("high".into()),
            working_directory: std::path::PathBuf::new(),
            initial_prompt: "look carefully".into(),
            request_key: "subtle-1".into(),
            created_at: new_child.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        };
        super::super::usage::record_child_accounting(&connection, &relation, Some("subtle"))
            .unwrap();
        super::super::usage::record_child_accounting(&connection, &relation, Some("oracle"))
            .unwrap();
        assert_eq!(
            category("SELECT category FROM subagent_accounting WHERE child_session_id='new-child'")
                .as_deref(),
            Some("subtle"),
            "a replay does not replace the category already stored"
        );
        let configuration: mj_core::state::SessionConfiguration = serde_json::from_value(
            serde_json::json!({"model": "claude-opus-5-5", "effort": "high"}),
        )
        .unwrap();
        super::super::usage::record_turn_selection(
            &connection,
            "new-child",
            "turn-1",
            &configuration,
        )
        .unwrap();
        super::super::usage::record_turn_selection(
            &connection,
            "new-child",
            "turn-1",
            &configuration,
        )
        .unwrap();
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='new-child' AND command_id='turn-1'"
            )
            .as_deref(),
            Some("subtle")
        );
        // The accounting row exists and its category is NULL, so the turn
        // copies NULL instead of becoming primary.
        super::super::usage::record_turn_selection(
            &connection,
            "old-child",
            "after-migration",
            &configuration,
        )
        .unwrap();
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='old-child' AND command_id='after-migration'"
            ),
            None
        );
        super::super::usage::record_turn_selection(
            &connection,
            "top",
            "turn-primary",
            &configuration,
        )
        .unwrap();
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='top' AND command_id='turn-primary'"
            )
            .as_deref(),
            Some("primary")
        );
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='top' AND command_id='legacy-top'"
            ),
            None,
            "the turn written before the column exists is not backfilled"
        );

        connection
            .execute(
                "UPDATE subagent_accounting SET task_name='renamed' WHERE child_session_id='new-child'",
                [],
            )
            .unwrap();
        connection
            .execute(
                "UPDATE session_turn_selections SET model='other-model'
                 WHERE session_id='new-child' AND command_id='turn-1'",
                [],
            )
            .unwrap();
        assert_eq!(
            category("SELECT category FROM subagent_accounting WHERE child_session_id='new-child'")
                .as_deref(),
            Some("subtle")
        );
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='new-child' AND command_id='turn-1'"
            )
            .as_deref(),
            Some("subtle")
        );
        connection
            .execute_batch(
                "INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name)
                     VALUES ('legacy-writer', 'parent', 'omitted');
                 INSERT INTO session_turn_selections(session_id, command_id, model, effort)
                     VALUES ('legacy-writer', 'omitted-turn', 'model', 'high');",
            )
            .unwrap();
        assert_eq!(
            category(
                "SELECT category FROM subagent_accounting WHERE child_session_id='legacy-writer'"
            ),
            None
        );
        assert_eq!(
            category(
                "SELECT category FROM session_turn_selections
                 WHERE session_id='legacy-writer' AND command_id='omitted-turn'"
            ),
            None
        );
    }

    #[test]
    fn oracle_migration_enables_existing_sessions_and_persists_override() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("oracle.sqlite3");
        let mut session = super::super::tests::session("existing", "project");
        save_session_to(&path, &session).unwrap();
        let connection = Connection::open(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        drop_environment_schema(&connection);
        restore_pre145_review_columns(&connection);
        connection
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN no_github_credentials;
             ALTER TABLE sessions DROP COLUMN oracle_choice;
             ALTER TABLE sessions DROP COLUMN oracle;
             DROP TABLE oracle_preference;
             ALTER TABLE turn_review_state DROP COLUMN declined_findings;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 111;
             UPDATE schema_compatibility SET minimum_compatible_version = 110 WHERE singleton = 1;
             PRAGMA user_version = 110;",
            )
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);
        let connection = open_writer(&path).unwrap();
        assert!(
            read_schema_state(&connection)
                .unwrap()
                .ensure_supported_by(110)
                .is_err()
        );
        drop(connection);
        assert!(load_state_from(&path).unwrap().sessions["existing"].oracle);
        session.oracle = false;
        session.oracle_choice = Some(Box::new(mj_core::config::SubagentChoice {
            model: "advisor".into(),
            effort: Some("high".into()),
        }));
        save_session_to(&path, &session).unwrap();
        let loaded = load_state_from(&path).unwrap();
        assert!(!loaded.sessions["existing"].oracle);
        assert_eq!(
            loaded.sessions["existing"].oracle_choice,
            session.oracle_choice
        );
    }

    #[test]
    fn subagent_policy_migration_preserves_legacy_choices_and_refuses_old_writers() {
        use mj_core::subagent::SubagentPolicy;
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("subagent-policy.sqlite3");
        for id in ["all", "native", "unset"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        let connection = Connection::open(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 55);
        connection
            .execute_batch(
                "UPDATE sessions SET mjolnir_subagents = 1 WHERE session_id = 'all';
             UPDATE sessions SET mjolnir_subagents = 0 WHERE session_id = 'native';
             ALTER TABLE sessions DROP COLUMN subagents;
             DROP TABLE subagent_preference;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 56;
             UPDATE schema_compatibility SET minimum_compatible_version = 55;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 55;",
            )
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);
        let upgraded = open_writer(&path).unwrap();
        assert!(
            read_schema_state(&upgraded)
                .unwrap()
                .ensure_supported_by(55)
                .is_err()
        );
        drop(upgraded);
        let state = load_state_from(&path).unwrap();
        assert_eq!(
            state.sessions["all"].subagents,
            Some(SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None
            })
        );
        assert_eq!(
            state.sessions["native"].subagents,
            Some(SubagentPolicy::Native)
        );
        assert_eq!(state.sessions["unset"].subagents, None);
        assert_eq!(
            state.last_subagent_policy_for("codex"),
            SubagentPolicy::Native
        );
    }

    #[test]
    fn quota_history_migration_is_atomic_and_preserves_compatibility_with_previous_writers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("quota-history.sqlite3");
        drop(open_writer(&path).unwrap());
        stamp_schema_version(&path, 102);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch(
            "INSERT INTO quota_reset_cache VALUES ('account', '{\"windows\":[]}');
             CREATE TRIGGER fail_quota_history BEFORE INSERT ON schema_migrations WHEN NEW.version=103
                 BEGIN SELECT RAISE(ABORT,'quota history migration'); END;"
        ).unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER fail_quota_history;")
            .unwrap();
        assert_eq!(read_schema_state(&connection).unwrap().revision, 102);
        assert!(
            !connection
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='quota_history')",
                    [],
                    |row| row.get::<_, bool>(0)
                )
                .unwrap()
        );
        migrate_schema(&connection, None).unwrap();
        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        schema
            .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
            .unwrap();
        assert_eq!(
            connection
                .query_row(
                    "SELECT body FROM quota_reset_cache WHERE identity='account'",
                    [],
                    |row| row.get::<_, String>(0)
                )
                .unwrap(),
            "{\"windows\":[]}"
        );

        // Revision 102 writes this cache and session state, but never history.
        // Observations have no foreign keys to operational records.
        connection.execute_batch(
            "INSERT INTO quota_history(identity,profile_id,harness,sampled_at_epoch_seconds,body)
                 VALUES ('account','codex','codex',123,'{\"windows\":[]}');
             UPDATE quota_reset_cache SET body='{}' WHERE identity='account';"
        ).unwrap();
        let mut record = super::super::test_session("kept", "project");
        super::super::sessions::save_session_to(&path, &record).unwrap();
        record.title = "Updated by the existing writer".into();
        super::super::sessions::save_session_to(&path, &record).unwrap();
        connection
            .execute("DELETE FROM sessions WHERE session_id=?1", [&record.id])
            .unwrap();
        assert_eq!(
            connection
                .query_row("SELECT body FROM quota_history", [], |row| row
                    .get::<_, String>(0))
                .unwrap(),
            "{\"windows\":[]}"
        );
    }

    #[test]
    fn restart_handoff_migration_preserves_legacy_intents_and_refuses_old_recovery() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("restart-handoff.sqlite3");
        drop(open_writer(&path).unwrap());
        stamp_schema_version(&path, 101);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch(
            "INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('kept','project','now');
             INSERT INTO sessions(session_id,title,harness_kind,last_profile,target_template_id,state,updated_at)
                 VALUES ('kept','Keep my work','codex','codex','podman','closing','now');
             INSERT INTO session_restart_intents(session_id,operation_id,phase,updated_at,checkpoint_sha256,checkpoint_started)
                 VALUES ('kept','restart-kept','stopping','now','sealed-sha',1);
             CREATE TRIGGER fail_restart_handoff BEFORE INSERT ON schema_migrations WHEN NEW.version=102
                 BEGIN SELECT RAISE(ABORT,'restart handoff migration'); END;"
        ).unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER fail_restart_handoff;")
            .unwrap();
        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(schema.revision, 101);
        assert_eq!(schema.minimum_compatible, Some(101));
        assert!(
            !legacy_schema::table_has_column(
                &connection,
                "session_restart_intents",
                "handoff_json"
            )
            .unwrap()
        );
        migrate_schema(&connection, None).unwrap();
        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(schema.ensure_supported_by(101).is_err());
        let intent = super::super::session_restart::load_session_restart_with(&connection, "kept")
            .unwrap()
            .unwrap();
        assert_eq!(intent.operation_id, "restart-kept");
        assert_eq!(intent.checkpoint_sha256.as_deref(), Some("sealed-sha"));
        assert!(intent.handoff.is_none());
        assert!(intent.checkpoint_started);
    }

    #[test]
    fn profile_subagent_preference_migration_preserves_fallback_and_refuses_old_writers() {
        use mj_core::subagent::SubagentPolicy;

        for (name, remembered, fail_first_attempt) in [
            ("populated", Some(SubagentPolicy::Native), true),
            ("empty", None, false),
        ] {
            let directory = tempfile::tempdir().unwrap();
            let path = directory.path().join(format!("{name}.sqlite3"));
            drop(open_writer(&path).unwrap());
            stamp_schema_version(&path, 100);
            let legacy = Connection::open(&path).unwrap();
            if let Some(policy) = &remembered {
                legacy
                    .execute(
                        "INSERT INTO subagent_preference(singleton, policy) VALUES(1, ?1)",
                        [serde_json::to_string(policy).unwrap()],
                    )
                    .unwrap();
            }
            if fail_first_attempt {
                legacy
                    .execute_batch(
                        "CREATE TRIGGER fail_profile_preference_migration
                     BEFORE INSERT ON schema_migrations WHEN NEW.version=101
                     BEGIN SELECT RAISE(ABORT,'profile preference migration'); END;",
                    )
                    .unwrap();
                assert!(migrate_schema(&legacy, None).is_err());
                legacy
                    .execute_batch("ROLLBACK; DROP TRIGGER fail_profile_preference_migration;")
                    .unwrap();
                let interrupted = read_schema_state(&legacy).unwrap();
                assert_eq!(interrupted.revision, 100);
                assert_eq!(interrupted.minimum_compatible, Some(100));
                assert!(
                    !legacy_schema::table_has_column(&legacy, "subagent_preference", "profile_id")
                        .unwrap()
                );
            }
            migrate_schema(&legacy, None).unwrap();
            let schema = read_schema_state(&legacy).unwrap();
            assert_eq!(schema.revision, SCHEMA_VERSION);
            assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
            assert!(schema.ensure_supported_by(100).is_err());
            assert!(
                legacy_schema::table_has_column(&legacy, "subagent_preference", "profile_id")
                    .unwrap()
            );
            assert!(
                !legacy_schema::table_has_column(&legacy, "subagent_preference", "singleton")
                    .unwrap()
            );
            drop(legacy);

            let state = load_state_from(&path).unwrap();
            assert_eq!(state.last_subagent_policies.get(""), remembered.as_ref());
        }
    }

    #[test]
    fn steering_migration_refuses_builds_that_cannot_read_returned_steers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("steering-migration.sqlite3");
        let record = super::super::tests::session("steered-session", "project");
        save_session_to(&path, &record).unwrap();
        let connection = Connection::open(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 47);
        connection
            .execute_batch(
                "DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 48;
             UPDATE schema_compatibility SET minimum_compatible_version = 47;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 47;",
            )
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);
        let upgraded = open_writer(&path).unwrap();
        let schema = read_schema_state(&upgraded).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let error = schema.ensure_supported_by(47).unwrap_err();
        assert!(matches!(
            error.downcast_ref::<StoreSchemaMismatch>().unwrap().reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        drop(upgraded);
        // The upgrade records `local` on a local placement.
        let mut record = record;
        record.machine_id = Some(mj_core::config::MachineId::local());
        assert_eq!(load_state_from(&path).unwrap().sessions[&record.id], record);
    }

    #[test]
    fn durable_target_migration_preserves_sessions_and_refuses_previous_builds() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("target-migration.sqlite3");
        let record = super::super::tests::session("preserved-session", "project");
        save_session_to(&path, &record).unwrap();
        let connection = Connection::open(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 45);
        connection
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN target_runtime_json;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 46;
             UPDATE schema_compatibility SET minimum_compatible_version = 44;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 45;",
            )
            .unwrap();
        forget_verified_schema(&path);
        let upgraded = open_writer(&path).unwrap();
        let schema = read_schema_state(&upgraded).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let error = schema.ensure_supported_by(45).unwrap_err();
        assert!(matches!(
            error.downcast_ref::<StoreSchemaMismatch>().unwrap().reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        drop(upgraded);
        let restored = load_state_from(&path).unwrap();
        // The upgrade records `local` on a local placement.
        let mut record = record;
        record.machine_id = Some(mj_core::config::MachineId::local());
        assert_eq!(restored.sessions[&record.id], record);
    }

    #[test]
    fn native_agents_and_unstructured_input_raise_the_store_compatibility_floor() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open_writer(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        restore_github_v84_schema(&connection);
        restore_pre101_subagent_preference(&connection);
        restore_review_state_schema(&connection, 38);
        connection
            .execute_batch(
                "BEGIN IMMEDIATE;
             DROP TABLE quota_reset_cache;
             DROP TABLE native_agent_transcript;
             DROP TABLE native_agents;
             DROP TABLE native_agent_replay;
             DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 39;
             UPDATE schema_compatibility SET minimum_compatible_version = 32;
             DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; DROP TABLE IF EXISTS subagent_accounting; DROP TABLE IF EXISTS session_turn_selections; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_restart_intents DROP COLUMN container_upgrade_json; ALTER TABLE mailbox_outbox DROP COLUMN failure; PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql, '''startup-cleanup'',', '') WHERE type='table' AND name='sessions'; PRAGMA writable_schema=RESET; PRAGMA user_version = 38;
             COMMIT;",
            )
            .unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let event = ApiEventData::InputRequired {
            request: None,
            turn_id: Some(1),
        };
        #[derive(serde::Deserialize)]
        struct LegacyInputEvent {
            #[serde(rename = "request")]
            _request: mj_core::elicitation::ElicitationRequest,
        }
        let encoded = serde_json::to_value(&event).unwrap();
        assert!(serde_json::from_value::<LegacyInputEvent>(encoded["data"].clone()).is_err());
    }

    #[test]
    fn permission_call_ids_raise_the_store_compatibility_floor() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let mut record = super::super::tests::session("approval", "project");
        record.state = mj_core::state::SessionState::Stopped;
        save_session_to(&path, &record).unwrap();
        let mut request = mj_core::elicitation::ElicitationRequest::from_acp_params(
            "tool-permission-0",
            serde_json::json!({
                "mode": "form", "sessionId": "approval", "message": "Run it?",
                "requestedSchema": {"type":"object", "required":["choice"],"properties":{
                    "choice":{"type":"string", "oneOf":[{"const":"approved", "title":"Yes"}]}}}
            }),
        )
        .unwrap();
        request.tool_permission = Some(mj_core::elicitation::ToolPermissionForm {
            skip: true,
            tool_call_id: None,
        });
        let mut materialized = super::super::test_fixtures::materialized_session("approval");
        materialized.pending_elicitations = vec![request.clone()];
        save_materialized_session_to(&path, &materialized).unwrap();

        stamp_schema_version(&path, 142);
        let previous = read_schema_state(&Connection::open(&path).unwrap()).unwrap();
        assert_eq!(previous.minimum_compatible, Some(142));
        previous.ensure_supported_by(142).unwrap();
        let upgraded = open_writer(&path).unwrap();
        let schema = read_schema_state(&upgraded).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert!(matches!(
            schema
                .ensure_supported_by(142)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            // A later breaking revision can raise the floor further.
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        drop(upgraded);

        let load = || {
            load_materialized_session_from(&path, "approval")
                .unwrap()
                .unwrap()
        };
        assert_eq!(load().pending_elicitations, [request.clone()]);
        request.tool_permission.as_mut().unwrap().tool_call_id = Some("call-1".into());
        materialized.pending_elicitations = vec![request.clone()];
        save_materialized_session_to(&path, &materialized).unwrap();
        assert_eq!(load().pending_elicitations, [request]);
    }

    #[test]
    fn native_use_archive_migration_fences_revision_145() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let conn = open_writer(&path).unwrap();
        drop(conn);

        stamp_schema_version(&path, 145);
        let previous = read_schema_state(&Connection::open(&path).unwrap()).unwrap();
        assert_eq!(previous.revision, 145);
        assert_eq!(previous.minimum_compatible, Some(145));
        previous.ensure_supported_by(145).unwrap();

        let upgraded = open_writer(&path).unwrap();
        let schema = read_schema_state(&upgraded).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(matches!(
            schema
                .ensure_supported_by(145)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible
            } if minimum_compatible >= 146
        ));
    }

    #[test]
    fn compatible_failure_receipts_are_invalidated_by_failure_writers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let mut record = super::super::tests::session("failure", "project");
        record.state = mj_core::state::SessionState::Stopped;
        record.last_error = Some("resume failed".into());
        save_session_to(&path, &record).unwrap();
        stamp_schema_version(&path, 130);
        let connection = open_writer(&path).unwrap();
        assert_eq!(
            read_schema_state(&connection).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
        let receipt =
            serde_json::to_string(&mj_core::attention::FailureIdentity::of(&record).unwrap())
                .unwrap();
        connection
            .execute(
                "UPDATE sessions SET dismissed_failure_json=?1 WHERE session_id='failure'",
                [&receipt],
            )
            .unwrap();
        // The real upsert names state/error even when only unrelated fields
        // change; it must preserve the receipt for that same failure.
        record.title = "renamed".into();
        record.draft_input = "draft".into();
        save_session_to(&path, &record).unwrap();
        assert_eq!(
            super::super::load_state_from(&path).unwrap().sessions["failure"].dismissed_failure,
            mj_core::attention::FailureIdentity::of(&record)
        );
        // A retry passes through a different state before failing identically.
        record.state = mj_core::state::SessionState::Provisioning;
        save_session_to(&path, &record).unwrap();
        record.state = mj_core::state::SessionState::Stopped;
        save_session_to(&path, &record).unwrap();
        assert!(
            super::super::load_state_from(&path).unwrap().sessions["failure"]
                .dismissed_failure
                .is_none()
        );
    }

    #[test]
    fn move_close_intent_migration_preserves_older_column_writes() {
        const NAME: &str = "move_close_intent_migration_preserves_older_column_writes";
        const CHILD: &str = "MJ_TEST_MOVE_CLOSE_MIGRATION";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
                module_path!(),
                NAME,
            ))
            .isolated_store(directory.path())
            .env(CHILD, "1")
            .run();
            return;
        }
        let path = mj_core::config::DataLayout::current()
            .root()
            .join("move-close-compat.sqlite3");
        for id in ["source", "later"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        stamp_schema_version(&path, 132);
        // Exact explicit-column UPSERT a revision-132 writer issues. It still
        // preserves the later column mechanically; revision 134 refuses such
        // a writer outright because it cannot record finished review output.
        let older_write = |connection: &Connection, session: &str, operation: &str| {
            connection.execute("INSERT INTO session_moves(session_id, operation_id, operation_json,source_environment_id)
                VALUES (?1,?2,?3,(SELECT environment_id FROM environment_bindings WHERE session_id=?1))
                ON CONFLICT(session_id) DO UPDATE SET source_environment_id=CASE WHEN session_moves.operation_id=excluded.operation_id THEN session_moves.source_environment_id ELSE excluded.source_environment_id END,
                operation_id=excluded.operation_id,
                operation_json=CASE WHEN session_moves.operation_id=excluded.operation_id AND json_extract(session_moves.operation_json, '$.cancellation_requested')=1
                    THEN json_set(excluded.operation_json, '$.cancellation_requested', json('true')) ELSE excluded.operation_json END",
                params![session, operation, serde_json::json!({"operation_id":operation,"cancellation_requested":true}).to_string()]).unwrap();
        };
        let old = Connection::open(&path).unwrap();
        older_write(&old, "source", "old-move");
        old.execute_batch("CREATE TRIGGER reject_close_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=133 BEGIN SELECT RAISE(ABORT,'injected migration failure'); END;").unwrap();
        assert!(migrate_schema(&old, None).is_err());
        assert_eq!(read_schema_state(&old).unwrap().revision, 132);
        assert_eq!(
            read_schema_state(&old).unwrap().minimum_compatible,
            Some(132)
        );
        assert!(
            !legacy_schema::table_has_column(&old, "session_moves", "close_requested_operation_id")
                .unwrap()
        );
        old.execute_batch("DROP TRIGGER reject_close_migration")
            .unwrap();
        drop(old);
        let writer = open_writer(&path).unwrap();
        let schema = read_schema_state(&writer).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        // The later fences refuse older daemons; the column preservation
        // checks below still exercise revision-132 SQL.
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(schema.ensure_supported_by(132).is_err());
        assert!(
            schema
                .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
                .is_ok()
        );
        let intent = |session: &str| {
            writer
                .query_row(
                    "SELECT close_requested_operation_id FROM session_moves WHERE session_id=?1",
                    [session],
                    |row| row.get::<_, Option<String>>(0),
                )
                .unwrap()
        };
        assert_eq!(intent("source"), None);
        writer.execute("UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id='source'", []).unwrap();
        older_write(&writer, "source", "old-move");
        writer.execute("UPDATE session_moves SET operation_json=json_set(operation_json,'$.cancellation_requested',json('true')), source_environment_id=source_environment_id WHERE session_id='source'", []).unwrap();
        assert_eq!(intent("source").as_deref(), Some("old-move"));
        older_write(&writer, "later", "inserted-move");
        assert_eq!(intent("later"), None);
        older_write(&writer, "source", "new-move");
        assert_eq!(intent("source"), None);
        writer.execute("UPDATE session_moves SET close_requested_operation_id='old-move' WHERE session_id='source'", []).unwrap();
        assert!(!writer.query_row("SELECT close_requested_operation_id=operation_id FROM session_moves WHERE session_id='source'", [], |row| row.get::<_, bool>(0)).unwrap());
        writer.execute("UPDATE session_moves SET close_requested_operation_id=operation_id WHERE session_id='source'", []).unwrap();
        // Older retry code reuses the operation ID, but explicitly resetting
        // cancellation invalidates the previous request in the same transaction.
        writer.execute("UPDATE session_moves SET operation_json=json_set(operation_json,'$.cancellation_requested',json('false')) WHERE session_id='source'", []).unwrap();
        assert_eq!(intent("source"), None);
    }

    #[test]
    fn create_intent_migration_keeps_older_writers_working_and_settles_with_the_session() {
        const NAME: &str =
            "create_intent_migration_keeps_older_writers_working_and_settles_with_the_session";
        const CHILD: &str = "MJ_TEST_CREATE_INTENT_MIGRATION";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
                module_path!(),
                NAME,
            ))
            .isolated_store(directory.path())
            .env(CHILD, "1")
            .run();
            return;
        }
        use mj_core::state::SessionState;
        let path = mj_core::config::DataLayout::current()
            .root()
            .join("create-intent-compat.sqlite3");
        let mut existing = super::super::tests::session("existing", "project");
        existing.state = SessionState::Provisioning;
        save_session_to(&path, &existing).unwrap();
        stamp_schema_version(&path, 133);
        // A revision-133 daemon fails the provisioning session and rewrites the row.
        let old = Connection::open(&path).unwrap();
        old.execute(
            "UPDATE sessions SET state='error' WHERE session_id='existing'",
            [],
        )
        .unwrap();
        drop(old);
        let writer = open_writer(&path).unwrap();
        assert_eq!(read_schema_state(&writer).unwrap().revision, SCHEMA_VERSION);
        assert_eq!(
            read_schema_state(&writer).unwrap().minimum_compatible,
            Some(MINIMUM_COMPATIBLE_VERSION)
        );
        drop(writer);
        let intents = |path: &Path| -> Vec<String> {
            let connection = Connection::open(path).unwrap();
            let mut statement = connection
                .prepare("SELECT session_id FROM session_create_intents ORDER BY session_id")
                .unwrap();
            statement
                .query_map([], |row| row.get(0))
                .unwrap()
                .map(Result::unwrap)
                .collect()
        };
        assert!(intents(&path).is_empty());
        let mut created = super::super::tests::session("created", "project");
        created.state = SessionState::Provisioning;
        super::super::save_new_session_to(&path, &created, None, true, false).unwrap();
        assert_eq!(intents(&path), ["created"]);
        // Provisioning writes keep it, including the move to Disconnected.
        created.state = SessionState::Disconnected;
        save_session_to(&path, &created).unwrap();
        super::super::sessions::save_lifecycle_session_to(&path, &created).unwrap();
        assert_eq!(intents(&path), ["created"]);
        // Committing or failing for good settles it with the same write.
        created.state = SessionState::Running;
        super::super::sessions::mark_session_worker_connected_to(
            &path, "created", None, "now", false,
        )
        .unwrap();
        assert!(intents(&path).is_empty());
        let mut failed = super::super::tests::session("failed", "project");
        failed.state = SessionState::Provisioning;
        super::super::save_new_session_to(&path, &failed, None, false, false).unwrap();
        failed.state = SessionState::Error;
        super::super::sessions::save_lifecycle_session_to(&path, &failed).unwrap();
        assert!(intents(&path).is_empty());
    }

    #[test]
    fn spawn_provenance_upgrade_preserves_historical_children_and_refuses_older_writers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("spawn-provenance.sqlite3");
        let (_, child) = super::super::tests::subagent_pair(&path);
        stamp_schema_version(&path, 175);
        let connection = Connection::open(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        state.ensure_supported_by(175).unwrap();
        migrate_schema(&connection, None).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert!(state.ensure_supported_by(175).is_err());
        assert!(
            state
                .ensure_supported_by(INTERRUPT_CONSENT_REVISION)
                .is_err()
        );
        state.ensure_supported_by(SCHEMA_VERSION).unwrap();
        let json: String = connection
            .query_row(
                "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
                [&child.id],
                |row| row.get(0),
            )
            .unwrap();
        let record: mj_core::subagent::SubagentRecord = serde_json::from_str(&json).unwrap();
        assert!(record.spawn_worktree.is_none());
        assert!(record.task_type.is_none());
        assert_eq!(record.initial_prompt, "say ready");
    }

    #[test]
    fn history_only_suspend_intent_migration_refuses_older_readers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let session = super::super::tests::session("history-intent", "project");
        super::super::save_session_to(&path, &session).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("ALTER TABLE session_suspend_generations DROP COLUMN history_only;
            INSERT INTO session_suspend_generations(session_id, generation) VALUES ('history-intent', 1);").unwrap();
        drop(connection);
        stamp_schema_version(&path, MIRROR_SEAL_REVISION);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(HISTORY_ONLY_INTENT_REVISION - 1)
                .is_err()
        );
        let history: bool = connection.query_row("SELECT history_only FROM session_suspend_generations WHERE session_id='history-intent'", [], |row| row.get(0)).unwrap();
        assert!(!history);
        connection.execute("UPDATE session_suspend_generations SET history_only=1 WHERE session_id='history-intent'", []).unwrap();
        connection.execute("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('history-intent', 2) ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation", []).unwrap();
        let history: bool = connection.query_row("SELECT history_only FROM session_suspend_generations WHERE session_id='history-intent'", [], |row| row.get(0)).unwrap();
        assert!(history);
    }

    #[test]
    fn projection_generation_migration_defaults_existing_rows_and_refuses_revision_180() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let session = super::super::tests::session("projection-generation", "project");
        super::super::save_new_session_to(&path, &session, None, false, false).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch("ALTER TABLE materialized_sessions DROP COLUMN projection_generation;")
            .unwrap();
        drop(connection);
        stamp_schema_version(&path, LIFECYCLE_MIRROR_INTENT_REVISION);
        let connection = open_writer(&path).unwrap();
        let generation: i64 = connection.query_row(
            "SELECT projection_generation FROM materialized_sessions WHERE session_id='projection-generation'",
            [],
            |row| row.get(0),
        ).unwrap();
        assert_eq!(generation, 0);
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(LIFECYCLE_MIRROR_INTENT_REVISION)
                .is_err()
        );
    }

    #[test]
    fn turn_selection_start_migration_preserves_legacy_writes() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("selection-start.sqlite");
        let mut record = super::super::tests::session("root", "project");
        record.native_session_id = Some("native-root".into());
        super::super::save_session_to(&path, &record).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','legacy'); ALTER TABLE session_turn_selections DROP COLUMN started_at_ms;").unwrap();
        drop(connection);
        stamp_schema_version(&path, PROJECTION_GENERATION_REVISION);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(PROJECTION_GENERATION_REVISION)
                .is_err()
        );
        let start: Option<i64> = connection.query_row("SELECT started_at_ms FROM session_turn_selections WHERE session_id='root' AND command_id='legacy'", [], |row| row.get(0)).unwrap();
        assert_eq!(start, None);
        // The conversation log is backfilled from the rows that already named
        // a conversation, so a session that is not running keeps its own.
        let logged: Vec<String> = connection
            .prepare("SELECT native_session_id FROM session_native_conversations WHERE session_id='root'")
            .unwrap()
            .query_map([], |row| row.get(0))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert_eq!(logged, ["native-root"]);
        connection.execute("INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','older-writer')", []).unwrap();
        connection.execute("UPDATE session_turn_selections SET model='model' WHERE session_id='root' AND command_id='legacy'", []).unwrap();
    }

    #[test]
    fn lifecycle_mirror_intent_migration_refuses_older_readers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let session = super::super::tests::session("lifecycle-intent", "project");
        super::super::save_session_to(&path, &session).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection.execute("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('lifecycle-intent', 1)", []).unwrap();
        drop(connection);
        stamp_schema_version(&path, MAILBOX_ATTEMPT_REVISION);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(
            state
                .ensure_supported_by(LIFECYCLE_MIRROR_INTENT_REVISION - 1)
                .is_err()
        );
        let generation: i64 = connection.query_row("SELECT generation FROM session_suspend_generations WHERE session_id='lifecycle-intent'", [], |row| row.get(0)).unwrap();
        assert_eq!(generation, 1);
    }

    #[test]
    fn mirror_only_stopped_session_survives_breaking_seal_migration() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let mut session = super::super::tests::session("mirror-floor", "project");
        session.state = SessionState::Stopped;
        super::super::save_session_to(&path, &session).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection
            .execute(
                "INSERT INTO session_mirrors VALUES ('mirror-floor', 7, 3, 'now', 'build', '{}')",
                [],
            )
            .unwrap();
        connection
            .execute_batch("DROP TABLE session_mirror_seals")
            .unwrap();
        drop(connection);
        stamp_schema_version(&path, 172);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(state.ensure_supported_by(172).is_err());
        let stored: (i64, String) = connection
            .query_row(
                "SELECT generation, build_dir FROM session_mirrors WHERE session_id='mirror-floor'",
                [],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .unwrap();
        assert_eq!(stored, (7, "build".into()));
        assert!(
            super::super::session_mirrors::has_checkpoint_with(&connection, "mirror-floor")
                .unwrap()
        );
    }

    #[test]
    fn session_mirror_migration_preserves_older_writes() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let session = super::super::tests::session("mirror-migration", "project");
        super::super::save_session_to(&path, &session).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection
            .execute_batch("DROP TABLE session_mirrors")
            .unwrap();
        drop(connection);
        stamp_schema_version(&path, 171);
        let connection = open_writer(&path).unwrap();
        read_schema_state(&connection)
            .unwrap()
            .ensure_supported_by(171)
            .unwrap_err();
        connection.execute("INSERT INTO session_mirrors VALUES ('mirror-migration', 1, 2, 'now', 'build', '{}')", []).unwrap();
        connection
            .execute(
                "UPDATE sessions SET title='old writer' WHERE session_id='mirror-migration'",
                [],
            )
            .unwrap();
        let title: String = connection
            .query_row(
                "SELECT title FROM sessions WHERE session_id='mirror-migration'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(title, "old writer");
        let build: String = connection
            .query_row(
                "SELECT build_dir FROM session_mirrors WHERE session_id='mirror-migration'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(build, "build");
    }

    #[test]
    fn older_readers_and_reopened_writers_preserve_a_compatible_future_schema() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open_writer(&path).unwrap();
        connection
            .execute_batch(
                "CREATE TABLE future_feature(value TEXT NOT NULL);
                 INSERT INTO future_feature VALUES ('preserve me');",
            )
            .unwrap();
        drop(connection);
        advance_test_schema(&path, SCHEMA_VERSION + 1, SCHEMA_VERSION);

        let reader = open_reader_strict(&path).unwrap();
        assert_eq!(
            reader
                .query_row("SELECT value FROM future_feature", [], |row| row
                    .get::<_, String>(0))
                .unwrap(),
            "preserve me"
        );
        assert!(reader.execute("DELETE FROM future_feature", []).is_err());
        drop(reader);

        // A repair would recreate this deliberately removed trigger. A future
        // schema is authoritative even when it differs from our own repairs.
        let raw = Connection::open(&path).unwrap();
        raw.execute_batch("DROP TRIGGER session_contexts_workspace_update;")
            .unwrap();
        drop(raw);
        let writer = open_writer(&path).unwrap();
        assert!(!writer.query_row("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'session_contexts_workspace_update')", [], |row| row.get::<_, bool>(0)).unwrap());
        assert_eq!(
            writer
                .query_row("SELECT value FROM future_feature", [], |row| row
                    .get::<_, String>(0))
                .unwrap(),
            "preserve me"
        );
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION + 1);
        assert_eq!(state.minimum_compatible, Some(SCHEMA_VERSION));
    }

    #[test]
    fn outcome_facts_migration_raises_the_floor() {
        // Exercise the removed-column migration against the previous writer's data,
        // including its applied snapshot, before checking older-store refusal.
        let cases = [
            ("whole", Some("4"), Some("8g"), None, Some((4, 8_u64 << 30))),
            (
                "fraction",
                Some("1.5"),
                Some("700m"),
                None,
                Some((2, 700_u64 << 20)),
            ),
            (
                "partial",
                Some("6"),
                None,
                Some(SessionResourceAllocation::Container {
                    cpus: 2,
                    memory_bytes: 4 << 30,
                }),
                Some((6, 4 << 30)),
            ),
            ("missing", Some("6"), None, None, None),
            ("invalid", None, Some("lots"), None, None),
            (
                "ec2",
                Some("4"),
                Some("8g"),
                Some(SessionResourceAllocation::AwsEc2 {
                    instance_type: "m5.large".into(),
                    vcpus: 2,
                    memory_bytes: 8 << 30,
                }),
                None,
            ),
        ];
        let fixture = tempfile::tempdir().unwrap();
        let old_path = fixture.path().join("sizes.sqlite3");
        for (id, _, _, allocation, _) in &cases {
            let mut record = super::super::tests::session(id, "project");
            record.resource_allocation = allocation.clone();
            save_session_to(&old_path, &record).unwrap();
        }
        stamp_schema_version(&old_path, 130);
        let raw = Connection::open(&old_path).unwrap();
        for (id, cpus, memory, _, _) in &cases {
            raw.execute(
                "UPDATE sessions SET container_cpus=?2,container_memory=?3 WHERE session_id=?1",
                params![id, cpus, memory],
            )
            .unwrap();
        }
        raw.execute("UPDATE sessions SET target_runtime_json=?1 WHERE session_id='whole'", [r#"{"kind":"local-podman","container_settings":{"additional_mounts":[],"resource_allocation":null,"cpus":"3","memory":"6g"}}"#]).unwrap();
        let runtime = {
            let runtime = mj_core::state::TargetRuntimeSettings::from(
                &mj_core::config::TargetTemplate::LocalBare,
            );
            let mut runtime = serde_json::to_value(runtime).unwrap();
            runtime["environment"]["container_cpus"] = "keep-this-variable".into();
            runtime["container_settings"] = serde_json::json!({"additional_mounts":[],"resource_allocation":null,"cpus":"3","memory":"6g"});
            runtime
        };
        let mut recovery =
            serde_json::to_value(super::super::tests::session("whole", "project")).unwrap();
        recovery["resource_allocation"] =
            serde_json::json!({"kind":"container","cpus":2,"memory_bytes":4_u64 << 30});
        recovery["container_cpus"] = "1.5".into();
        recovery["container_memory"] = "700m".into();
        recovery["target_runtime"] = runtime.clone();
        let mut transfer_source = recovery.clone();
        transfer_source["container_cpus"] = "6".into();
        transfer_source
            .as_object_mut()
            .unwrap()
            .remove("container_memory");
        let prepared = serde_json::json!({"launch_args":[],"runtime":runtime,"state":{"phase":"launch_pending"}});
        let operation = serde_json::json!({
            "operation_id":"legacy-size-move", "selection":{"session_id":"whole"},
            "source_profile_id":"codex", "source_target_template_id":"local",
            "source_target":null, "source_native_session_id":null, "source_additional_mounts":[],
            "source_resource_allocation":null, "destination_target":null,
            "destination_native_session_id":null, "destination_store_id":null,
            "configuration_fingerprint":"kept", "checkpoint":null, "recovery_session":recovery,
            "prepared_destination":prepared, "queue":"start", "phase":"capturing",
            "queue_admission_started":false, "queue_admission_finished":false,
            "cancellation_requested":false, "created_at":"created", "updated_at":"updated", "error":null
        });
        raw.execute("INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES('whole','legacy-size-move',?1)", [operation.to_string()]).unwrap();
        raw.execute("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at) VALUES('legacy-size-move','whole',?1,'[]','created')", [transfer_source.to_string()]).unwrap();
        let (environment_id, placement): (String, String) = raw.query_row("SELECT e.environment_id,e.placement_json FROM environments e JOIN environment_bindings b USING(environment_id) WHERE b.session_id='whole'", [], |row|Ok((row.get(0)?,row.get(1)?))).unwrap();
        let mut placement: serde_json::Value = serde_json::from_str(&placement).unwrap();
        placement["runtime"] = runtime.clone();
        placement["prepared_destination"] =
            serde_json::json!({"operation_id":"legacy-size-move","destination":prepared});
        raw.execute(
            "UPDATE environments SET placement_json=?2 WHERE environment_id=?1",
            params![environment_id, placement.to_string()],
        )
        .unwrap();
        raw.execute(
            "UPDATE environment_workers SET runtime_json=?1 WHERE worker_session_id='whole'",
            [runtime.to_string()],
        )
        .unwrap();
        let mut preparing = operation.clone();
        preparing["operation_id"] = "preparing-size-move".into();
        preparing["selection"]["session_id"] = "partial".into();
        preparing["recovery_session"] = serde_json::Value::Null;
        preparing["prepared_destination"] = serde_json::Value::Null;
        preparing["source_resource_allocation"] =
            serde_json::json!({"kind":"container","cpus":2,"memory_bytes":4_u64 << 30});
        raw.execute("INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES('partial','preparing-size-move',?1)", [preparing.to_string()]).unwrap();
        let changes = super::super::container_size::migrate(&raw).unwrap();
        assert_eq!(changes.len(), cases.len() + 5);
        assert!(!legacy_schema::table_has_column(&raw, "sessions", "container_cpus").unwrap());
        assert!(!legacy_schema::table_has_column(&raw, "sessions", "container_memory").unwrap());
        for (id, _, _, old, expected) in &cases {
            let text: Option<String> = raw
                .query_row(
                    "SELECT resource_allocation FROM sessions WHERE session_id=?1",
                    [id],
                    |r| r.get(0),
                )
                .unwrap();
            let allocation: Option<SessionResourceAllocation> = text
                .as_deref()
                .map(serde_json::from_str)
                .transpose()
                .unwrap();
            let expected = expected
                .map(
                    |(cpus, memory_bytes)| SessionResourceAllocation::Container {
                        cpus,
                        memory_bytes,
                    },
                )
                .or_else(|| old.clone());
            assert_eq!(allocation, expected, "{id}");
        }
        let runtime: String = raw
            .query_row(
                "SELECT target_runtime_json FROM sessions WHERE session_id='whole'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        let runtime: serde_json::Value = serde_json::from_str(&runtime).unwrap();
        let settings = &runtime["container_settings"];
        assert!(settings.get("cpus").is_none());
        assert!(settings.get("memory").is_none());
        assert_eq!(
            settings["resource_allocation"],
            serde_json::json!({"kind":"container","cpus":3,"memory_bytes":6_u64 << 30})
        );
        let preparing = super::super::session_move::load_move_operation_with(&raw, "partial")
            .unwrap()
            .unwrap();
        assert_eq!(
            preparing.source_resource_allocation,
            Some(SessionResourceAllocation::Container {
                cpus: 6,
                memory_bytes: 4 << 30
            })
        );
        let moved = super::super::session_move::load_move_operation_with(&raw, "whole").unwrap();
        // Hard-won: #1538: a pre-upgrade Move intent with override keys stopped decoding
        assert!(
            moved.is_some(),
            "the migrated durable Move must remain recoverable"
        );
        let moved = moved.unwrap();
        assert_eq!(
            moved.source_resource_allocation,
            Some(SessionResourceAllocation::Container {
                cpus: 2,
                memory_bytes: 700 << 20
            })
        );
        assert_eq!(
            moved.recovery_session.as_ref().unwrap().resource_allocation,
            Some(SessionResourceAllocation::Container {
                cpus: 2,
                memory_bytes: 700 << 20
            })
        );
        let expected_snapshot = Some(SessionResourceAllocation::Container {
            cpus: 3,
            memory_bytes: 6 << 30,
        });
        for runtime in [
            moved
                .recovery_session
                .as_ref()
                .unwrap()
                .target_runtime
                .as_deref()
                .unwrap(),
            &moved.prepared_destination.as_ref().unwrap().runtime,
        ] {
            assert_eq!(runtime.environment["container_cpus"], "keep-this-variable");
            assert_eq!(
                runtime
                    .container_settings
                    .as_ref()
                    .unwrap()
                    .resource_allocation,
                expected_snapshot
            );
        }
        let retained: String = raw.query_row("SELECT source_json FROM retained_move_sources WHERE operation_id='legacy-size-move'", [], |row|row.get(0)).unwrap();
        let retained: SessionRecord = serde_json::from_str(&retained).unwrap();
        assert_eq!(
            retained.resource_allocation,
            Some(SessionResourceAllocation::Container {
                cpus: 6,
                memory_bytes: 4 << 30
            })
        );
        assert_eq!(
            retained
                .target_runtime
                .as_ref()
                .unwrap()
                .container_settings
                .as_ref()
                .unwrap()
                .resource_allocation,
            expected_snapshot
        );
        // This store is mid-migration, before `machine_id` exists.
        let environment =
            super::super::environments::read_environment_before_machine_id(&raw, &environment_id)
                .unwrap()
                .unwrap();
        assert_eq!(
            environment
                .placement
                .runtime
                .unwrap()
                .container_settings
                .unwrap()
                .resource_allocation,
            expected_snapshot
        );
        assert_eq!(
            environment
                .placement
                .prepared_destination
                .unwrap()
                .destination
                .runtime
                .container_settings
                .unwrap()
                .resource_allocation,
            expected_snapshot
        );
        let worker_runtime: String = raw
            .query_row(
                "SELECT runtime_json FROM environment_workers WHERE worker_session_id='whole'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        let worker_runtime: mj_core::state::TargetRuntimeSettings =
            serde_json::from_str(&worker_runtime).unwrap();
        assert_eq!(
            worker_runtime
                .container_settings
                .unwrap()
                .resource_allocation,
            expected_snapshot
        );
        let schema = read_schema_state(&raw).unwrap();
        assert_eq!(schema.minimum_compatible, Some(132));
        assert!(matches!(
            schema
                .ensure_supported_by(131)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: 132
            }
        ));
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let record = super::super::tests::session("facts-upgrade", "project");
        save_session_to(&path, &record).unwrap();
        stamp_schema_version(&path, 117);
        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        // A revision-117 build is refused: its decoder of a stored outcome
        // rejects the field a sub-agent's worker adds.
        state.ensure_supported_by(117).unwrap_err();
        assert!(state.ensure_supported_by(118).is_err());
        state.ensure_supported_by(SCHEMA_VERSION).unwrap();
    }

    #[test]
    fn github_credential_policy_survives_migration_and_refuses_older_writers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let mut record = super::super::tests::session("credential-upgrade", "project");
        save_session_to(&path, &record).unwrap();
        stamp_schema_version(&path, 118);
        let connection = open_writer(&path).unwrap();
        let schema = read_schema_state(&connection).unwrap();
        assert!(schema.ensure_supported_by(118).is_err());
        drop(connection);
        assert!(!load_state_from(&path).unwrap().sessions[&record.id].no_github_credentials);
        record.no_github_credentials = true;
        save_session_to(&path, &record).unwrap();
        assert!(load_state_from(&path).unwrap().sessions[&record.id].no_github_credentials);
    }

    #[test]
    fn mailbox_reset_migration_seeds_existing_frontiers_and_preserves_compatibility() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let record = super::super::tests::session("mailbox-upgrade", "project");
        save_session_to(&path, &record).unwrap();
        stamp_schema_version(&path, 85);
        let connection = Connection::open(&path).unwrap();
        connection
            .execute(
                "UPDATE materialized_sessions SET applied_event_ordinal=42 WHERE session_id=?1",
                [&record.id],
            )
            .unwrap();
        drop(connection);
        let connection = open_writer(&path).unwrap();
        read_schema_state(&connection)
            .unwrap()
            .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
            .unwrap();
        let frontier: u64 = connection
            .query_row(
                "SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1",
                [&record.id],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(frontier, 42);
        drop(connection);
        save_session_to(&path, &record).unwrap();
        let connection = open_writer(&path).unwrap();
        let preserved: u64 = connection
            .query_row(
                "SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1",
                [&record.id],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(preserved, frontier);
        connection
            .execute("DELETE FROM sessions WHERE session_id=?1", [&record.id])
            .unwrap();
        assert!(
            !connection
                .prepare("SELECT 1 FROM mailbox_reset_frontiers WHERE session_id=?1")
                .unwrap()
                .exists([&record.id])
                .unwrap()
        );
    }

    #[test]
    fn prompt_history_keeps_top_level_prompts_and_its_index_follows_previous_writers() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open_writer(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        drop_environment_schema(&connection);
        // Rewind to revision 115, then store what a revision-115 build kept:
        // a top-level prompt, a child's spawn instructions and a destroyed
        // session's prompt.
        restore_pre116_prompt_history(&connection, 115);
        connection
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN no_github_credentials;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 116;
                 UPDATE schema_compatibility SET minimum_compatible_version = 114;
                 PRAGMA user_version = 115;",
            )
            .unwrap();
        let session = |id: &str| {
            format!(
                "INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('{id}', 'project', 'now');
                 INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                      target_template_id, state, updated_at)
                     VALUES ('{id}', '{id}', 'codex', 'codex', 'local', 'error', 'now');"
            )
        };
        let prompt = |id: &str, ordinal: i64, text: &str| {
            format!(
                "INSERT INTO prompt_history(session_id, event_ordinal, submitted_at, text)
                     VALUES ('{id}', {ordinal}, 'now', '{text}');"
            )
        };
        connection
            .execute_batch(&format!(
                "{}{}{}
                 INSERT INTO subagent_sessions(child_session_id, parent_session_id,
                                               request_key, record_json)
                     VALUES ('child', 'top', 'child', '{{}}');
                 INSERT INTO session_contexts(session_id, bundle_id, created_at)
                     VALUES ('destroyed', 'project', 'now');
                 {}{}{}",
                session("top"),
                session("child"),
                session("other"),
                prompt("top", 1, "Fix the Parser"),
                prompt("child", 1, "parser instructions for a child"),
                prompt("destroyed", 1, "parser prompt of a destroyed session"),
            ))
            .unwrap();
        drop(connection);
        forget_verified_schema(&path);

        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        state
            .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
            .expect("the store is readable at the compatibility floor");
        let matching = |query: &str| -> Vec<String> {
            connection
                .prepare(
                    "SELECT p.text FROM prompt_history_text f
                     JOIN prompt_history p ON p.history_id = f.rowid
                     WHERE prompt_history_text MATCH ?1 ORDER BY f.rowid",
                )
                .unwrap()
                .query_map([query], |row| row.get(0))
                .unwrap()
                .collect::<rusqlite::Result<_>>()
                .unwrap()
        };
        let stored = || -> i64 {
            connection
                .query_row("SELECT count(*) FROM prompt_history", [], |row| row.get(0))
                .unwrap()
        };
        assert_eq!(matching("\"the parser\""), ["Fix the Parser"]);
        assert_eq!(
            stored(),
            1,
            "child and destroyed-session prompts are deleted"
        );

        // The writes a revision-115 build makes, in plain SQL.
        connection
            .execute_batch(&format!(
                "{}{}
                 UPDATE prompt_history SET text = 'renamed prompt'
                     WHERE session_id = 'top' AND event_ordinal = 1;",
                prompt("child", 2, "parser follow-up for a child"),
                prompt("top", 2, "parser follow-up"),
            ))
            .unwrap();
        assert_eq!(matching("\"parser\""), ["parser follow-up"]);
        assert_eq!(matching("\"renamed\""), ["renamed prompt"]);
        assert_eq!(stored(), 2, "a child's prompt is never stored");

        // A prompt stored before its session became a child goes when it does.
        connection
            .execute_batch(&format!(
                "{}{}
                 INSERT INTO subagent_sessions(child_session_id, parent_session_id,
                                               request_key, record_json)
                     VALUES ('late', 'top', 'late', '{{}}');",
                session("late"),
                prompt("late", 1, "parser instructions stored early"),
            ))
            .unwrap();
        assert_eq!(matching("\"parser\""), ["parser follow-up"]);

        // Destroying a session removes its prompts and their index entries.
        connection
            .execute_batch(&format!(
                "{}
                 DELETE FROM sessions WHERE session_id = 'other';",
                prompt("other", 1, "parser prompt of another session"),
            ))
            .unwrap();
        assert_eq!(matching("\"parser\""), ["parser follow-up"]);
        assert_eq!(stored(), 2);
        // Hard-won: a58ad7eb8: a stale chat's abandoned prompt was stored after its session was destroyed
        connection
            .execute_batch(&format!(
                "{}{}",
                prompt("other", 2, "parser prompt after destroy"),
                prompt("destroyed", 2, "parser prompt with only a context"),
            ))
            .unwrap();
        assert_eq!(stored(), 2, "a destroyed session's prompt is not stored");
        connection
            .execute(
                "INSERT INTO prompt_history_text(prompt_history_text) VALUES ('integrity-check')",
                [],
            )
            .expect("the index agrees with prompt_history");
    }

    #[test]
    fn stopped_targetless_sessions_lose_their_worker_restart_intents_and_others_keep_them() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open_writer(&path).unwrap();
        restore_github_v166_schema(&connection);
        restore_pre153_transcript_layout(&connection);
        drop_environment_schema(&connection);
        // Rewind to revision 116 and store what a revision-116 build left:
        // intents of a closed child, of a stopped session that still names a
        // container, of a failed child and of a live session.
        connection
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN no_github_credentials;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 117;
                 UPDATE schema_compatibility SET minimum_compatible_version = 114;
                 PRAGMA user_version = 116;",
            )
            .unwrap();
        for (id, state, phase, target) in [
            ("closed-child", "stopped", "swapping", false),
            ("kept-container", "stopped", "awaiting_readiness", true),
            ("failed-child", "error", "awaiting_readiness", false),
            ("live", "running", "swapping", false),
        ] {
            connection
                .execute_batch(&format!(
                    "INSERT INTO session_contexts(session_id, bundle_id, created_at)
                         VALUES ('{id}', 'project', 'now');
                     INSERT INTO sessions(session_id, title, harness_kind, last_profile,
                                          target_template_id, state, updated_at)
                         VALUES ('{id}', '{id}', 'codex', 'codex', 'local', '{state}', 'now');
                     INSERT INTO worker_restart_intents(session_id, operation_id, target_json,
                                                        desired_build, phase)
                         VALUES ('{id}', 'op-{id}', '{{}}', '', '{phase}');"
                ))
                .unwrap();
            if target {
                connection
                    .execute(
                        "INSERT INTO session_targets(session_id, kind, resource_id)
                         VALUES (?1, 'local-podman', 'container')",
                        [id],
                    )
                    .unwrap();
            }
        }
        drop(connection);
        forget_verified_schema(&path);

        let connection = open_writer(&path).unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        state
            .ensure_supported_by(MINIMUM_COMPATIBLE_VERSION)
            .expect("a revision-116 build still reads and writes the store");
        let remaining: Vec<String> = connection
            .prepare("SELECT session_id FROM worker_restart_intents ORDER BY session_id")
            .unwrap()
            .query_map([], |row| row.get(0))
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap();
        assert_eq!(remaining, ["failed-child", "kept-container", "live"]);
    }

    #[test]
    fn turn_profile_migration_backfills_live_sessions_and_stays_compatible() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        for (id, profile) in [("kept", "codex2"), ("destroyed", "codex")] {
            let mut record = super::super::tests::session(id, "project");
            record.last_profile = profile.into();
            save_session_to(&path, &record).unwrap();
        }
        stamp_schema_version(&path, 92);
        let old = Connection::open(&path).unwrap();
        old.execute_batch(
            "INSERT INTO session_turn_selections(session_id,command_id,model,effort)
                 VALUES ('kept','one','sol','high'),('destroyed','one','luna','low');
             DELETE FROM sessions WHERE session_id='destroyed';",
        )
        .unwrap();
        drop(old);
        let boundary = Connection::open(&path).unwrap();
        boundary.execute_batch("CREATE TRIGGER released_boundary BEFORE INSERT ON schema_migrations WHEN NEW.version=95 BEGIN SELECT RAISE(ABORT,'released boundary'); END;").unwrap();
        assert!(migrate_schema(&boundary, None).is_err());
        boundary.execute_batch("ROLLBACK").unwrap();
        let upgraded = boundary;
        let state = read_schema_state(&upgraded).unwrap();
        assert_eq!(state.revision, 94);
        state.ensure_supported_by(92).unwrap();
        // A revision-92 daemon names its columns and leaves the profile unknown.
        upgraded
            .execute_batch(
                "INSERT INTO session_turn_selections(session_id,command_id,model,effort)
                 VALUES ('kept','two','sol','high');",
            )
            .unwrap();
        let profiles = upgraded
            .prepare(
                "SELECT session_id, command_id, profile FROM session_turn_selections ORDER BY 1, 2",
            )
            .unwrap()
            .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))
            .unwrap()
            .collect::<rusqlite::Result<Vec<(String, String, Option<String>)>>>()
            .unwrap();
        assert_eq!(
            profiles,
            [
                ("destroyed".into(), "one".into(), None),
                ("kept".into(), "one".into(), Some("codex2".into())),
                ("kept".into(), "two".into(), None),
            ]
        );
    }

    #[test]
    fn invalid_compatibility_metadata_refuses_readers_and_writers() {
        for alteration in [
            "DROP TABLE schema_compatibility",
            "DELETE FROM schema_compatibility",
            "PRAGMA ignore_check_constraints = ON; UPDATE schema_compatibility SET minimum_compatible_version = 0",
            "UPDATE schema_compatibility SET minimum_compatible_version = 99999",
            "PRAGMA ignore_check_constraints = ON; UPDATE schema_compatibility SET singleton = 2",
            "PRAGMA ignore_check_constraints = ON; INSERT INTO schema_compatibility VALUES (2, 30)",
            "DROP TABLE schema_compatibility; CREATE TABLE schema_compatibility(singleton, minimum_compatible_version); INSERT INTO schema_compatibility VALUES (1, 'invalid')",
            "DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)",
        ] {
            for future in [false, true] {
                let directory = tempfile::tempdir().unwrap();
                let path = directory.path().join("mj.sqlite3");
                drop(open_writer(&path).unwrap());
                if future {
                    advance_test_schema(&path, SCHEMA_VERSION + 1, SCHEMA_VERSION);
                }
                let raw = Connection::open(&path).unwrap();
                drop_environment_schema(&raw);
                drop_environment_schema(&raw);
                raw.execute_batch(alteration).unwrap();
                let before: i64 = raw
                    .query_row("PRAGMA schema_version", [], |row| row.get(0))
                    .unwrap();
                // Exercise the cached path as well as a fresh writer open.
                for error in [
                    open_reader_strict(&path).unwrap_err(),
                    open_writer(&path).unwrap_err(),
                ] {
                    let mismatch = error.downcast_ref::<StoreSchemaMismatch>().unwrap();
                    assert_eq!(
                        mismatch.reason,
                        StoreSchemaMismatchReason::InvalidCompatibilityMetadata,
                        "{alteration}"
                    );
                }
                forget_verified_schema(&path);
                assert!(open_writer(&path).is_err(), "{alteration}");
                let after: i64 = raw
                    .query_row("PRAGMA schema_version", [], |row| row.get(0))
                    .unwrap();
                assert_eq!(
                    before, after,
                    "a rejected open repaired schema: {alteration}"
                );
            }
        }
    }

    #[test]
    fn a_failed_baseline_leaves_an_empty_store_that_a_retry_creates() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = Connection::open(&path).unwrap();
        // A table the baseline also creates makes its batch fail part way.
        connection
            .execute_batch("CREATE TABLE workspaces(conflict TEXT)")
            .unwrap();

        let error = migrate_schema(&connection, None).unwrap_err();

        assert!(format!("{error:#}").contains("create baseline database schema"));
        assert!(
            connection.is_autocommit(),
            "the failed baseline left a transaction open"
        );
        assert_eq!(read_schema_state(&connection).unwrap().revision, 0);
        let tables: i64 = connection
            .query_row(
                "SELECT count(*) FROM sqlite_schema WHERE type = 'table'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(tables, 1, "only the conflicting table remains");

        connection.execute_batch("DROP TABLE workspaces").unwrap();
        drop(connection);
        let writer = open_writer(&path).unwrap();
        let state = read_schema_state(&writer).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
    }

    /// A store ahead of this build cannot be fixed by starting a daemon of
    /// this build, so the reader must not say so. This is the message the
    /// incident in #24 printed twice a second for an hour.
    #[test]
    fn operator_away_migration_refuses_previous_readers_and_writers() {
        const CHILD: &str = "MJ_OPERATOR_AWAY_MIGRATION_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
                module_path!(),
                "operator_away_migration_refuses_previous_readers_and_writers",
            ))
            .env(CHILD, "1")
            .isolated_store(directory.path())
            .run();
            return;
        }
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("away-migration.sqlite");
        save_session_to(&path, &super::super::tests::session("session", "project")).unwrap();
        stamp_schema_version(&path, 98);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("CREATE TRIGGER fail_away_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=99 BEGIN SELECT RAISE(ABORT,'away migration'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER fail_away_migration;")
            .unwrap();
        let before = read_schema_state(&connection).unwrap();
        assert_eq!(before.revision, 98);
        assert_eq!(before.minimum_compatible, Some(98));
        assert!(
            !legacy_schema::table_has_column(
                &connection,
                "materialized_sessions",
                "operator_away_event_frontier"
            )
            .unwrap()
        );
        connection.execute_batch("CREATE TRIGGER stop_before_profile_preference BEFORE INSERT ON schema_migrations WHEN NEW.version=101 BEGIN SELECT RAISE(ABORT,'profile preference migration'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER stop_before_profile_preference;")
            .unwrap();
        let revision_100 = read_schema_state(&connection).unwrap();
        assert_eq!(revision_100.revision, 100);
        assert_eq!(revision_100.minimum_compatible, Some(100));
        assert!(connection
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND name='startup_steps_session_deleted')",
                [],
                |row| row.get::<_, bool>(0),
            )
            .unwrap());
        connection.execute_batch("CREATE TRIGGER stop_before_stored_answers BEFORE INSERT ON schema_migrations WHEN NEW.version=113 BEGIN SELECT RAISE(ABORT,'stored answers migration'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER stop_before_stored_answers;")
            .unwrap();
        let before_answers = read_schema_state(&connection).unwrap();
        assert_eq!(before_answers.revision, 112);
        assert_eq!(before_answers.minimum_compatible, Some(111));
        before_answers.ensure_supported_by(112).unwrap();
        migrate_schema(&connection, None).unwrap();
        let schema = read_schema_state(&connection).unwrap();
        assert_eq!(schema.revision, SCHEMA_VERSION);
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        assert!(matches!(
            schema
                .ensure_supported_by(112)
                .unwrap_err()
                .downcast_ref::<StoreSchemaMismatch>()
                .unwrap()
                .reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        let error = schema.ensure_supported_by(98).unwrap_err();
        assert!(matches!(
            error.downcast_ref::<StoreSchemaMismatch>().unwrap().reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        ));
        assert_eq!(schema.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        connection
            .execute("UPDATE operator_away SET away=1,revision=7", [])
            .unwrap();
        connection.execute("UPDATE materialized_sessions SET operator_away_event_frontier=20 WHERE session_id='session'",[]).unwrap();
        // New writers preserve the durable flag and replay frontier across ordinary session updates.
        connection.execute("UPDATE materialized_sessions SET applied_event_ordinal=2,pending_elicitations_json='[]' WHERE session_id='session'",[]).unwrap();
        assert_eq!(connection.query_row("SELECT operator_away_event_frontier FROM materialized_sessions WHERE session_id='session'",[],|r|r.get::<_,u64>(0)).unwrap(),20);
        assert!(load_state_from(&path).unwrap().operator_presence.away);
        assert_eq!(
            connection
                .query_row("SELECT revision FROM operator_away", [], |r| r
                    .get::<_, u64>(0))
                .unwrap(),
            7
        );
    }

    #[test]
    fn question_frontier_migration_is_atomic_and_preserved_by_previous_writers() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("question-frontier.sqlite");
        save_session_to(&path, &super::super::tests::session("child", "project")).unwrap();
        let connection = Connection::open(&path).unwrap();
        connection
            .execute(
                "UPDATE materialized_sessions SET applied_event_ordinal=7 WHERE session_id='child'",
                [],
            )
            .unwrap();
        drop(connection);
        stamp_schema_version(&path, 92);
        let connection = Connection::open(&path).unwrap();
        connection.execute_batch("CREATE TRIGGER stop_question_migration BEFORE INSERT ON schema_migrations WHEN NEW.version=94 BEGIN SELECT RAISE(ABORT,'question frontier fixture'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection
            .execute_batch("ROLLBACK; DROP TRIGGER stop_question_migration;")
            .unwrap();
        assert!(
            !legacy_schema::table_has_column(
                &connection,
                "materialized_sessions",
                "input_required_event_frontier"
            )
            .unwrap()
        );
        assert_eq!(read_schema_state(&connection).unwrap().revision, 93);
        connection.execute_batch("CREATE TRIGGER released_boundary BEFORE INSERT ON schema_migrations WHEN NEW.version=95 BEGIN SELECT RAISE(ABORT,'released boundary'); END;").unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        connection.execute_batch("ROLLBACK").unwrap();
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, 94);
        assert_eq!(state.minimum_compatible, Some(92));
        state.ensure_supported_by(92).unwrap();
        // The old writer names only the old projection columns. Its update
        // must not erase the new build's already-delivered question frontier.
        connection.execute("UPDATE materialized_sessions SET applied_event_ordinal=2, pending_elicitations_json='[]' WHERE session_id='child'", []).unwrap();
        assert_eq!(connection.query_row("SELECT input_required_event_frontier FROM materialized_sessions WHERE session_id='child'", [], |row| row.get::<_,u64>(0)).unwrap(), 7);
    }

    #[test]
    fn strict_reader_reports_a_newer_store_without_blaming_the_daemon() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        drop(open_writer(&path).unwrap());
        stamp_schema_version(&path, SCHEMA_VERSION + 1);

        let error = open_reader_strict(&path).unwrap_err();

        let mismatch = error
            .chain()
            .find_map(|cause| cause.downcast_ref::<StoreSchemaMismatch>())
            .expect("the reader reports the mismatch as a typed cause");
        assert_eq!(mismatch.found, SCHEMA_VERSION + 1);
        assert_eq!(mismatch.supported, SCHEMA_VERSION);
        let message = mismatch.to_string();
        assert!(message.contains("upgrade Mjolnir"), "got {message}");
        assert!(
            !message.contains("start the Mjolnir daemon"),
            "got {message}"
        );
    }

    /// A store behind this build keeps the advice that works, verbatim, so
    /// existing log greps and runbooks keep matching.
    #[test]
    fn strict_reader_keeps_the_migrate_advice_when_the_store_is_behind() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        drop(open_writer(&path).unwrap());
        let raw = Connection::open(&path).unwrap();
        raw.execute_batch(&format!(
            "UPDATE schema_compatibility SET minimum_compatible_version = {0};
             DELETE FROM schema_migrations WHERE version > {0};
             INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES ({0}, 'test');
             PRAGMA user_version = {0};",
            SCHEMA_VERSION - 1
        ))
        .unwrap();
        drop(raw);

        let error = open_reader_strict(&path).unwrap_err();

        let mismatch = error
            .chain()
            .find_map(|cause| cause.downcast_ref::<StoreSchemaMismatch>())
            .expect("the reader reports the mismatch as a typed cause");
        assert_eq!(
            mismatch.to_string(),
            format!(
                "Mjolnir database schema {} is not the supported schema {SCHEMA_VERSION}; \
                 start the Mjolnir daemon to migrate it",
                SCHEMA_VERSION - 1
            )
        );
    }

    #[test]
    fn strict_reader_rejects_mutation() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        drop(open_writer(&path).unwrap());

        let reader = open_reader_strict(&path).unwrap();
        let error = reader
            .execute("CREATE TABLE forbidden(value TEXT)", [])
            .unwrap_err();
        assert!(
            matches!(
                error.sqlite_error_code(),
                Some(rusqlite::ErrorCode::ReadOnly)
            ),
            "unexpected mutation error: {error}"
        );
    }

    fn opened_readers() -> usize {
        OPENED_READERS.with(std::cell::Cell::get)
    }

    fn has_workspace(reader: &Connection, name: &str) -> bool {
        reader
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM workspaces WHERE name = ?1)",
                [name],
                |row| row.get(0),
            )
            .unwrap()
    }

    fn add_workspace(path: &Path, name: &str) {
        open_writer(path)
            .unwrap()
            .execute(
                "INSERT INTO workspaces(workspace_id, name, name_key, created_at, last_opened_at)
                 VALUES (?1, ?1, ?1, 'now', 'now')",
                [name],
            )
            .unwrap();
    }

    /// Reads reuse an idle connection instead of opening one and parsing the
    /// schema again, and still see every write committed since.
    #[test]
    fn strict_readers_are_reused_and_see_later_commits() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        drop(open_writer(&path).unwrap());
        let before = opened_readers();
        assert!(!has_workspace(&open_reader_strict(&path).unwrap(), "later"));
        add_workspace(&path, "later");
        for _ in 0..20 {
            assert!(has_workspace(&open_reader_strict(&path).unwrap(), "later"));
        }
        assert_eq!(
            opened_readers() - before,
            1,
            "one connection served every read"
        );

        // Two readers at once need two connections; both are kept afterwards.
        let first = open_reader_strict(&path).unwrap();
        let second = open_reader_strict(&path).unwrap();
        drop((first, second));
        assert_eq!(opened_readers() - before, 2);
        drop(open_reader_strict(&path).unwrap());
        drop(open_reader_strict(&path).unwrap());
        assert_eq!(opened_readers() - before, 2);

        // A connection given back inside a transaction is not reused.
        let reader = open_reader_strict(&path).unwrap();
        reader.execute_batch("BEGIN").unwrap();
        drop(reader);
        let (first, second) = (
            open_reader_strict(&path).unwrap(),
            open_reader_strict(&path).unwrap(),
        );
        assert!(first.is_autocommit() && second.is_autocommit());
        assert_eq!(opened_readers() - before, 3);
    }

    /// An idle connection must not outlive the store it was opened on, and
    /// must not hide a migration another build made while it sat idle.
    #[test]
    #[cfg_attr(windows, ignore = "#1299: Windows file locking and directory times")]
    fn idle_readers_follow_store_replacement_and_schema_changes() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        drop(open_writer(&path).unwrap());
        add_workspace(&path, "old store");
        drop(open_reader_strict(&path).unwrap());

        for suffix in ["", "-wal", "-shm"] {
            let file = PathBuf::from(format!("{}{suffix}", path.display()));
            if file.exists() {
                fs::remove_file(file).unwrap();
            }
        }
        forget_verified_schema(&path);
        drop(open_writer(&path).unwrap());
        add_workspace(&path, "new store");
        let reader = open_reader_strict(&path).unwrap();
        assert!(has_workspace(&reader, "new store"));
        assert!(!has_workspace(&reader, "old store"));
        drop(reader);

        drop(open_reader_strict(&path).unwrap());
        stamp_schema_version(&path, SCHEMA_VERSION + 1);
        let error = open_reader_strict(&path).unwrap_err();
        assert!(
            error
                .chain()
                .any(|cause| cause.downcast_ref::<StoreSchemaMismatch>().is_some()),
            "a reused connection checks compatibility like a new one: {error:#}"
        );
    }

    #[test]
    fn closing_consent_migration_persists_consent_and_refuses_revision_146() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        {
            let connection = open_writer(&path).unwrap();
            restore_github_v166_schema(&connection);
            restore_pre153_transcript_layout(&connection);
            connection
                .execute_batch(
                    "ALTER TABLE sessions DROP COLUMN closing_consent;
                     UPDATE schema_compatibility SET minimum_compatible_version = 146 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 147;
                     PRAGMA user_version = 146;",
                )
                .unwrap();
        }
        forget_verified_schema(&path);
        let connection = open_writer(&path).unwrap();
        assert!(
            super::legacy_schema::table_has_column(&connection, "sessions", "closing_consent")
                .unwrap(),
            "migration 147 must add sessions.closing_consent"
        );
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let err = state.ensure_supported_by(146).unwrap_err();
        let mismatch = err.downcast_ref::<StoreSchemaMismatch>().unwrap();
        assert_eq!(
            mismatch.reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        );
    }

    #[test]
    fn host_snapshot_cache_migration_148_creates_table() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        {
            let connection = open_writer(&path).unwrap();
            restore_github_v166_schema(&connection);
            restore_pre153_transcript_layout(&connection);
            connection
                .execute_batch(
                    "DROP TABLE host_snapshot_cache;
                     UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 148;
                     PRAGMA user_version = 147;",
                )
                .unwrap();
        }
        forget_verified_schema(&path);
        let connection = open_writer(&path).unwrap();
        let table_exists: bool = connection
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'host_snapshot_cache')",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert!(
            table_exists,
            "migration 148 must create host_snapshot_cache"
        );
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
    }

    #[test]
    fn move_origin_delta_migration_149_adds_grants_and_refuses_revision_148() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        {
            let connection = open_writer(&path).unwrap();
            restore_github_v166_schema(&connection);
            restore_pre153_transcript_layout(&connection);
            connection
                .execute_batch(
                    "DROP TABLE ec2_move_grants;
                     DROP TABLE daemon_instance_metadata;
                     UPDATE schema_compatibility SET minimum_compatible_version = 147 WHERE singleton = 1;
                     DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 149;
                     PRAGMA user_version = 148;",
                )
                .unwrap();
        }
        forget_verified_schema(&path);
        let connection = open_writer(&path).unwrap();
        let has_grants: i64 = connection
            .query_row(
                "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ec2_move_grants'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(has_grants, 1, "migration 149 must create ec2_move_grants");
        let has_meta: i64 = connection
            .query_row(
                "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='daemon_instance_metadata'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(
            has_meta, 1,
            "migration 149 must create daemon_instance_metadata"
        );
        let state = read_schema_state(&connection).unwrap();
        assert_eq!(state.revision, SCHEMA_VERSION);
        assert_eq!(state.minimum_compatible, Some(MINIMUM_COMPATIBLE_VERSION));
        let err = state.ensure_supported_by(148).unwrap_err();
        let mismatch = err.downcast_ref::<StoreSchemaMismatch>().unwrap();
        assert_eq!(
            mismatch.reason,
            StoreSchemaMismatchReason::Incompatible {
                minimum_compatible: MINIMUM_COMPATIBLE_VERSION
            }
        );
    }

    #[test]
    fn migration_tuning_guard_restores_pragmas_on_success_and_aborted_migration() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open_writer(&path).unwrap();
        let expected_cache: i64 = connection
            .pragma_query_value(None, "cache_size", |row| row.get(0))
            .unwrap();
        let expected_temp: i64 = connection
            .pragma_query_value(None, "temp_store", |row| row.get(0))
            .unwrap();
        let expected_mmap: i64 = connection
            .pragma_query_value(None, "mmap_size", |row| row.get(0))
            .unwrap();
        let expected_threads: i64 = connection
            .pragma_query_value(None, "threads", |row| row.get(0))
            .unwrap();
        let expected_sync: i64 = connection
            .pragma_query_value(None, "synchronous", |row| row.get(0))
            .unwrap();
        assert_eq!(expected_sync, 2, "open_writer starts with synchronous=FULL");

        restore_github_v166_schema(&connection);
        // Rewind to revision 154 and abort inside its transaction; Drop must
        // restore cache/mmap/threads without panicking while in-transaction.
        connection
            .execute_batch(
                "ALTER TABLE sessions DROP COLUMN staged_aws_profile;
                 ALTER TABLE worker_restart_intents DROP COLUMN staged_aws_profile;
                 DROP TRIGGER IF EXISTS temp.mj_observe_materialized_sessions_UPDATE; ALTER TABLE materialized_sessions DROP COLUMN last_command_result_json; ALTER TABLE sessions DROP COLUMN close_kind; DELETE FROM schema_migrations WHERE version >= 155;
                 UPDATE schema_compatibility SET minimum_compatible_version = 153 WHERE singleton = 1;
                 PRAGMA user_version = 154;
                 CREATE TRIGGER abort_v155 BEFORE INSERT ON schema_migrations WHEN NEW.version = 155
                     BEGIN SELECT RAISE(ABORT, 'injected failure'); END;",
            )
            .unwrap();
        assert!(migrate_schema(&connection, None).is_err());
        if !connection.is_autocommit() {
            connection.execute_batch("ROLLBACK").unwrap();
        }
        assert_eq!(
            connection
                .pragma_query_value(None, "cache_size", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_cache
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "mmap_size", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_mmap
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "threads", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_threads
        );

        // Removing the trigger and rerunning restores every PRAGMA including
        // synchronous=FULL and temp_store.
        connection
            .execute_batch("DROP TRIGGER abort_v155; PRAGMA synchronous = FULL;")
            .unwrap();
        migrate_schema(&connection, None).unwrap();
        assert_eq!(
            connection
                .pragma_query_value(None, "cache_size", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_cache
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "temp_store", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_temp
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "mmap_size", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_mmap
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "threads", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_threads
        );
        assert_eq!(
            connection
                .pragma_query_value(None, "synchronous", |row| row.get::<_, i64>(0))
                .unwrap(),
            expected_sync
        );
    }

    #[test]
    fn scoped_foreign_key_check_detects_related_violations_and_skips_unrelated_tables() {
        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch(
                "PRAGMA foreign_keys = OFF;
                 CREATE TABLE parent_a (id TEXT PRIMARY KEY) STRICT;
                 CREATE TABLE child_a (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent_a(id)) STRICT;
                 CREATE TABLE parent_b (id TEXT PRIMARY KEY) STRICT;
                 CREATE TABLE child_b (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent_b(id)) STRICT;
                 INSERT INTO parent_a VALUES ('a1');
                 INSERT INTO child_a VALUES ('ca1', 'a1');
                 INSERT INTO child_b VALUES ('cb1', 'missing-b');",
            )
            .unwrap();
        // Unrelated table `child_b` has a violation, so checking `parent_a` must not flag it.
        assert!(!has_foreign_key_violation_for_tables(&connection, &["parent_a"]).unwrap());
        // Checking `parent_b` (referenced by `child_b`) or `child_b` itself catches it.
        assert!(has_foreign_key_violation_for_tables(&connection, &["parent_b"]).unwrap());
        assert!(has_foreign_key_violation_for_tables(&connection, &["child_b"]).unwrap());
        // Introducing an orphan in `child_a` is caught when checking `parent_a`.
        connection
            .execute("INSERT INTO child_a VALUES ('ca2', 'missing-a')", [])
            .unwrap();
        assert!(has_foreign_key_violation_for_tables(&connection, &["parent_a"]).unwrap());
    }

    fn schema_objects(connection: &Connection) -> Vec<(String, String, String, String)> {
        connection
            .prepare(
                "SELECT type, name, tbl_name, sql FROM sqlite_schema
                 WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'
                 ORDER BY type, name",
            )
            .unwrap()
            .query_map([], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?))
            })
            .unwrap()
            .collect::<rusqlite::Result<_>>()
            .unwrap()
    }
}
