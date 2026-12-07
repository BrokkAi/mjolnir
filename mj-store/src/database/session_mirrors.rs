use super::*;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionMirrorRecord {
    pub session_id: String,
    pub generation: i64,
    pub capture_ordinal: i64,
    pub published_at: String,
    pub build_dir: String,
    pub manifest_json: String,
    pub is_sealed: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub enum PublishOutcome {
    Published {
        replaced_build_dir: Option<String>,
        generation: i64,
        published_at_ms: i64,
    },
    Stale,
}

pub fn publish_generation(
    session_id: &str,
    generation: i64,
    capture_ordinal: i64,
    build_dir: &str,
    manifest_json: &str,
    is_final: bool,
) -> Result<PublishOutcome> {
    let session_id = session_id.to_owned();
    let build_dir = build_dir.to_owned();
    let manifest_json = manifest_json.to_owned();
    submit_database_write("publish session mirror", move |connection| {
        publish_with(
            connection,
            &session_id,
            generation,
            capture_ordinal,
            &build_dir,
            &manifest_json,
            is_final,
        )
    })
}

fn publish_with(
    connection: &mut Connection,
    session_id: &str,
    generation: i64,
    capture_ordinal: i64,
    build_dir: &str,
    manifest_json: &str,
    is_final: bool,
) -> Result<PublishOutcome> {
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    // A rollback may restart the source before its Running transition clears
    // the intent. Capturing may retry a final sync; later Move phases can
    // retry the destination because no prompt is admitted before Running.
    if !is_final
        && tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id=?1)",
            [session_id],
            |row| row.get::<_, bool>(0),
        )?
    {
        return Ok(PublishOutcome::Stale);
    }
    let previous: Option<(i64, String)> = tx
        .query_row(
            "SELECT generation, build_dir FROM session_mirrors WHERE session_id=?1",
            [session_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    if previous.as_ref().is_some_and(|(old, _)| *old >= generation) {
        return Ok(PublishOutcome::Stale);
    }
    let published_at_ms = Utc::now().timestamp_millis();
    let published_at = chrono::DateTime::from_timestamp_millis(published_at_ms)
        .context("mirror publication timestamp out of range")?
        .to_rfc3339();
    tx.execute("INSERT INTO session_mirrors (session_id, generation, capture_ordinal, published_at, build_dir, manifest_json) VALUES (?1, ?2, ?3, ?4, ?5, ?6) ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, capture_ordinal=excluded.capture_ordinal, published_at=excluded.published_at, build_dir=excluded.build_dir, manifest_json=excluded.manifest_json WHERE excluded.generation > session_mirrors.generation", params![session_id, generation, capture_ordinal, published_at, build_dir, manifest_json])?;
    tx.commit()?;
    Ok(PublishOutcome::Published {
        replaced_build_dir: previous.map(|(_, dir)| dir),
        generation,
        published_at_ms,
    })
}

/// Seal only the currently published generation in the lifecycle owner's transaction.
pub fn seal_published_generation(
    tx: &Transaction<'_>,
    session_id: &str,
    generation: i64,
) -> Result<bool> {
    Ok(tx.execute("INSERT INTO session_mirror_seals (session_id, generation) SELECT session_id, generation FROM session_mirrors WHERE session_id=?1 AND generation=?2 ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation", params![session_id, generation])? != 0)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SuspendGeneration {
    Published { generation: i64, history_only: bool },
}

/// Persist the final publication identity only while this session is closing.
pub fn record_suspend_generation(
    session_id: &str,
    generation: i64,
    history_only: bool,
) -> Result<()> {
    ensure!(generation > 0, "invalid suspend generation");
    let session_id = session_id.to_owned();
    submit_database_write("record suspend generation", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let changed = tx.execute(
            "INSERT INTO session_suspend_generations (session_id, generation, history_only) SELECT s.session_id, m.generation, ?3 FROM sessions s JOIN session_mirrors m ON m.session_id=s.session_id WHERE s.session_id=?1 AND s.state IN ('closing','destroying') AND m.generation=?2 ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, history_only=excluded.history_only",
            params![session_id, generation, history_only],
        )?;
        ensure!(
            changed == 1,
            "suspend generation is no longer published or session is not closing"
        );
        tx.commit()?;
        Ok(())
    })
}

pub fn load_suspend_generation(session_id: &str) -> Result<Option<SuspendGeneration>> {
    let connection = open_reader(&database_path())?;
    let generation: Option<(i64, bool)> = connection
        .query_row(
            "SELECT generation, history_only FROM session_suspend_generations WHERE session_id=?1",
            [session_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    // Zero was the unpublished intent written by older daemons. Recovery
    // treats it like an absent publication and repeats the capture.
    Ok(generation.and_then(|(generation, history_only)| {
        (generation > 0).then_some(SuspendGeneration::Published {
            generation,
            history_only,
        })
    }))
}

pub fn load_published_generation(session_id: &str) -> Result<Option<SessionMirrorRecord>> {
    let connection = open_reader(&database_path())?;
    Ok(connection.query_row("SELECT m.session_id, m.generation, m.capture_ordinal, m.published_at, m.build_dir, m.manifest_json, EXISTS(SELECT 1 FROM session_mirror_seals s WHERE s.session_id=m.session_id AND s.generation=m.generation) FROM session_mirrors m WHERE m.session_id=?1", [session_id], |row| Ok(SessionMirrorRecord { session_id: row.get(0)?, generation: row.get(1)?, capture_ordinal: row.get(2)?, published_at: row.get(3)?, build_dir: row.get(4)?, manifest_json: row.get(5)?, is_sealed: row.get(6)? })).optional()?)
}

pub fn referenced_build_dirs() -> Result<BTreeSet<(String, String)>> {
    let connection = open_reader(&database_path())?;
    let mut stmt = connection.prepare("SELECT session_id, build_dir FROM session_mirrors")?;
    let rows = stmt.query_map([], |row| Ok((row.get(0)?, row.get(1)?)))?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

pub struct SessionMirrorSweepSnapshot {
    pub sessions: BTreeSet<String>,
    pub builds: BTreeSet<(String, String)>,
}

/// Read sweep ownership and publications from one database snapshot.
pub fn session_mirror_sweep_snapshot() -> Result<SessionMirrorSweepSnapshot> {
    let mut connection = open_reader(&database_path())?;
    let tx = connection.transaction()?;
    let sessions = {
        let mut stmt = tx.prepare("SELECT session_id FROM sessions")?;
        let rows = stmt.query_map([], |row| row.get(0))?;
        rows.collect::<rusqlite::Result<BTreeSet<_>>>()?
    };
    let builds = {
        let mut stmt = tx.prepare("SELECT session_id, build_dir FROM session_mirrors")?;
        let rows = stmt.query_map([], |row| Ok((row.get(0)?, row.get(1)?)))?;
        rows.collect::<rusqlite::Result<BTreeSet<_>>>()?
    };
    tx.commit()?;
    Ok(SessionMirrorSweepSnapshot { sessions, builds })
}

pub(super) fn has_checkpoint_with(connection: &Connection, session_id: &str) -> Result<bool> {
    Ok(connection.query_row("SELECT EXISTS(SELECT 1 FROM session_checkpoints WHERE session_id=?1 UNION ALL SELECT 1 FROM session_mirrors WHERE session_id=?1)", [session_id], |row| row.get(0))?)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn session_mirror_publication_and_cascade() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite");
        let session = super::super::tests::session("mirror", "project");
        super::super::save_new_session_to(&path, &session, None, false, false).unwrap();
        let mut connection = open(&path).unwrap();
        let first = publish_with(&mut connection, "mirror", 1, 2, "first", "{}", false).unwrap();
        let PublishOutcome::Published {
            replaced_build_dir,
            generation,
            published_at_ms,
        } = first
        else {
            panic!("first publication was stale");
        };
        assert_eq!(replaced_build_dir, None);
        assert_eq!(generation, 1);
        let stored: String = connection
            .query_row(
                "SELECT published_at FROM session_mirrors WHERE session_id='mirror'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(
            chrono::DateTime::parse_from_rfc3339(&stored)
                .unwrap()
                .timestamp_millis(),
            published_at_ms
        );
        assert_eq!(
            publish_with(&mut connection, "mirror", 1, 3, "stale", "{}", false).unwrap(),
            PublishOutcome::Stale
        );
        let tx = connection.transaction().unwrap();
        assert!(seal_published_generation(&tx, "mirror", 1).unwrap());
        let sealed: bool = tx.query_row("SELECT EXISTS(SELECT 1 FROM session_mirror_seals s JOIN session_mirrors m USING(session_id) WHERE s.generation=m.generation)", [], |row| row.get(0)).unwrap();
        assert!(sealed);
        tx.commit().unwrap();
        let second = publish_with(&mut connection, "mirror", 2, 4, "second", "{}", false).unwrap();
        assert!(
            matches!(second, PublishOutcome::Published { replaced_build_dir: Some(ref dir), generation: 2, .. } if dir == "first")
        );
        let tx = connection.transaction().unwrap();
        assert!(!seal_published_generation(&tx, "mirror", 1).unwrap());
        let sealed: bool = tx.query_row("SELECT EXISTS(SELECT 1 FROM session_mirror_seals s JOIN session_mirrors m USING(session_id) WHERE s.generation=m.generation)", [], |row| row.get(0)).unwrap();
        assert!(!sealed);
        tx.commit().unwrap();
        assert!(has_checkpoint_with(&connection, "mirror").unwrap());
        connection
            .execute("DELETE FROM sessions WHERE session_id='mirror'", [])
            .unwrap();
        assert!(!has_checkpoint_with(&connection, "mirror").unwrap());
    }

    #[test]
    fn lifecycle_intent_fences_ordinary_publication() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite");
        let session = super::super::tests::session("mirror", "project");
        super::super::save_new_session_to(&path, &session, None, false, false).unwrap();
        let mut connection = open(&path).unwrap();
        publish_with(&mut connection, "mirror", 1, 1, "first", "{}", false).unwrap();
        connection.execute("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('mirror', 1)", []).unwrap();
        assert_eq!(
            publish_with(&mut connection, "mirror", 2, 2, "ordinary", "{}", false).unwrap(),
            PublishOutcome::Stale
        );
        assert!(matches!(
            publish_with(&mut connection, "mirror", 2, 2, "final", "{}", true).unwrap(),
            PublishOutcome::Published { generation: 2, .. }
        ));
    }

    #[test]
    fn lifecycle_generation_survives_provisioning_and_running_writes() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite");
        let mut session = super::super::tests::session("mirror", "project");
        super::super::save_new_session_to(&path, &session, None, false, false).unwrap();
        let connection = open(&path).unwrap();
        connection.execute("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('mirror', 1)", []).unwrap();
        drop(connection);
        for state in [
            SessionState::Provisioning,
            SessionState::Error,
            SessionState::Running,
        ] {
            session.state = state;
            super::super::sessions::save_lifecycle_session_to(&path, &session).unwrap();
            let connection = open(&path).unwrap();
            let generation: i64 = connection
                .query_row(
                    "SELECT generation FROM session_suspend_generations WHERE session_id='mirror'",
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(generation, 1);
        }
    }
}
