use super::*;

/// A public failure sentence waiting to be recorded in a session's
/// conversation. The command ID is the notice's relay identity and stays the
/// same across delivery attempts, so the relay accepts a retry once and never
/// records the sentence twice.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionNotice {
    pub command_id: String,
    pub session_id: String,
    pub text: String,
}

pub fn enqueue_session_notice(session_id: &str, text: &str) -> Result<SessionNotice> {
    let session_id = session_id.to_owned();
    let text = text.to_owned();
    submit_database_write("enqueue session notice", move |connection| {
        enqueue_session_notice_with(connection, &session_id, &text)
    })
}

pub(super) fn enqueue_session_notice_with(
    connection: &Connection,
    session_id: &str,
    text: &str,
) -> Result<SessionNotice> {
    let command_id: String = connection.query_row(
        "INSERT INTO session_notices(command_id, session_id, text, created_at_ms)
         VALUES ('action-notice-' || lower(hex(randomblob(16))), ?1, ?2, ?3)
         RETURNING command_id",
        params![
            session_id,
            text,
            mj_core::clock::epoch_millis().max(0) as u64
        ],
        |row| row.get(0),
    )?;
    Ok(SessionNotice {
        command_id,
        session_id: session_id.to_owned(),
        text: text.to_owned(),
    })
}

pub fn load_session_notices(session_id: &str) -> Result<Vec<SessionNotice>> {
    let mut reader = open_reader(&database_path())?;
    let connection = reader.transaction()?;
    load_session_notices_from(&connection, session_id)
}

pub fn load_all_session_notices() -> Result<Vec<SessionNotice>> {
    let mut reader = open_reader(&database_path())?;
    let connection = reader.transaction()?;
    load_all_session_notices_from(&connection)
}

pub(super) fn load_all_session_notices_from(connection: &Connection) -> Result<Vec<SessionNotice>> {
    let mut statement = connection.prepare(
        "SELECT command_id, session_id, text
         FROM session_notices ORDER BY session_id, created_at_ms, rowid",
    )?;
    let rows = statement
        .query_map([], |row| {
            Ok(SessionNotice {
                command_id: row.get(0)?,
                session_id: row.get(1)?,
                text: row.get(2)?,
            })
        })?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    Ok(rows)
}

pub(super) fn load_session_notices_from(
    connection: &Connection,
    session_id: &str,
) -> Result<Vec<SessionNotice>> {
    let mut statement = connection.prepare(
        "SELECT command_id, session_id, text
         FROM session_notices WHERE session_id = ?1
         ORDER BY created_at_ms, rowid",
    )?;
    let rows = statement
        .query_map([session_id], |row| {
            Ok(SessionNotice {
                command_id: row.get(0)?,
                session_id: row.get(1)?,
                text: row.get(2)?,
            })
        })?
        .collect::<std::result::Result<Vec<_>, _>>()?;
    Ok(rows)
}

pub fn delete_session_notice(command_id: &str) -> Result<()> {
    let command_id = command_id.to_owned();
    submit_database_write("delete session notice", move |connection| {
        delete_session_notice_with(connection, &command_id)
    })
}

pub(super) fn delete_session_notice_with(connection: &Connection, command_id: &str) -> Result<()> {
    connection.execute(
        "DELETE FROM session_notices WHERE command_id = ?1",
        [command_id],
    )?;
    Ok(())
}
