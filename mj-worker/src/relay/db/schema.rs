use anyhow::{Context, Result, ensure};
use rusqlite::Connection;
use std::fs::OpenOptions;
use std::path::Path;

/// Establish exclusive WAL before issuing any other SQL statement.
pub(super) fn open_connection(root: &Path) -> Result<Connection> {
    open_connection_at(&root.join(mj_core::relay::RELAY_DB_FILE))
}

/// Establish exclusive WAL on an explicit database path (live or staged).
pub(super) fn open_connection_at(path: &Path) -> Result<Connection> {
    let mut options = OpenOptions::new();
    options.write(true).create(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let file = options
        .open(path)
        .with_context(|| format!("open {}", path.display()))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        file.set_permissions(std::fs::Permissions::from_mode(0o600))?;
    }
    drop(file);
    let conn = Connection::open(path)?;
    conn.execute_batch("PRAGMA locking_mode = EXCLUSIVE;")?;
    let journal_mode: String = conn.query_row("PRAGMA journal_mode = WAL", [], |row| row.get(0))?;
    ensure!(
        journal_mode.eq_ignore_ascii_case("wal"),
        "relay database did not enter WAL mode: {journal_mode}"
    );
    conn.execute_batch(
        "PRAGMA synchronous = FULL; PRAGMA wal_autocheckpoint = 1000; PRAGMA busy_timeout = 0;",
    )?;
    Ok(conn)
}

pub(super) fn create_schema(conn: &Connection) -> Result<()> {
    conn.execute_batch(r#"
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
        CREATE TABLE outbox_events (
            ordinal INTEGER PRIMARY KEY, format INTEGER NOT NULL,
            previous_digest TEXT NOT NULL, digest TEXT NOT NULL,
            recorded_at_ms INTEGER NOT NULL, command_id TEXT, payload BLOB NOT NULL
        );
        PRAGMA user_version = 1;
    "#)?;
    Ok(())
}
