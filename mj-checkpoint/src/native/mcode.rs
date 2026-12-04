//! Workspace relocation for MiniMax Code's runtime database.

use std::path::Path;

use anyhow::{Context, Result};
use rusqlite::Connection;

/// Record `target_cwd` as session `id`'s workspace. mcode 0.8.2 refuses
/// `session/load` when the requested cwd is not the workspace in the
/// session's record ("Requested cwd does not match the persisted session
/// workspace"), so a restore at a new workspace path rewrites the record's
/// columns and the copy inside its JSON. The record's project needs no
/// rewrite: mcode moves the session to the project of its new workspace when
/// it loads it.
pub(crate) fn relocate(data: &[u8], id: &str, target_cwd: &Path) -> Result<Vec<u8>> {
    let cwd = target_cwd
        .to_str()
        .context("MiniMax Code working directory is not UTF-8")?;
    let scratch = tempfile::tempdir()?;
    let path = scratch.path().join("runtime-state.sqlite");
    std::fs::write(&path, data)?;
    {
        let copy = Connection::open(&path)?;
        copy.execute(
            "UPDATE local_runtime_sessions
             SET workspace_dir = ?1, project_workspace_dir = ?1,
                 record_json = json_replace(record_json, '$.workspaceDir', ?1)
             WHERE session_id = ?2",
            [cwd, id],
        )?;
        copy.execute_batch("PRAGMA wal_checkpoint(TRUNCATE)")?;
    }
    Ok(std::fs::read(&path)?)
}
