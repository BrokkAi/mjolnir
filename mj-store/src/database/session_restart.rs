//! Durable intent for one daemon-owned session restart.

use super::*;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SessionRestartPhase {
    Stopping,
    RestoringInPlace,
    RecreatingContainer,
    CancelRequested,
    Fallback,
}

impl SessionRestartPhase {
    fn as_str(self) -> &'static str {
        match self {
            Self::Stopping => "stopping",
            Self::RestoringInPlace => "restoring_in_place",
            Self::RecreatingContainer => "recreating_container",
            Self::CancelRequested => "cancel_requested",
            Self::Fallback => "fallback",
        }
    }

    fn parse(value: &str) -> Result<Self> {
        match value {
            "stopping" => Ok(Self::Stopping),
            "restoring_in_place" => Ok(Self::RestoringInPlace),
            "recreating_container" => Ok(Self::RecreatingContainer),
            "cancel_requested" => Ok(Self::CancelRequested),
            "fallback" => Ok(Self::Fallback),
            _ => bail!("unknown session restart phase {value:?}"),
        }
    }

    fn can_follow(self, next: Self) -> bool {
        self == next
            || next == Self::CancelRequested
            || matches!(
                (self, next),
                (
                    Self::Stopping,
                    Self::RestoringInPlace | Self::RecreatingContainer | Self::Fallback
                ) | (Self::RestoringInPlace, Self::Fallback)
                    | (Self::RecreatingContainer, Self::RestoringInPlace)
            )
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionRestartIntent {
    pub session_id: String,
    pub operation_id: String,
    pub phase: SessionRestartPhase,
    pub checkpoint_sha256: Option<String>,
    pub handoff: Option<CheckpointMetadata>,
    pub checkpoint_started: bool,
    pub container_recreation_acknowledged: bool,
    /// Historical automatic recreation intent. New daemons never create one;
    /// recovery retains this marker to reconcile operations accepted by older builds.
    pub automatic: bool,
    pub container_upgrade: Option<crate::targets::RetainedContainer>,
}

/// Create one intent, or return the unfinished intent the session already owns.
pub fn begin_session_restart(
    session_id: &str,
    operation_id: &str,
    cancelled: Arc<AtomicBool>,
    _container_recreation_acknowledged: bool,
) -> Result<SessionRestartIntent> {
    begin_session_restart_with(session_id, operation_id, cancelled, None, None)
}

pub fn begin_container_upgrade(
    session_id: &str,
    operation_id: &str,
    cancelled: Arc<AtomicBool>,
    plan: crate::targets::RetainedContainer,
    settings: Option<mj_core::state::ContainerSettingsChange>,
) -> Result<SessionRestartIntent> {
    begin_session_restart_with(session_id, operation_id, cancelled, Some(plan), settings)
}

fn begin_session_restart_with(
    session_id: &str,
    operation_id: &str,
    cancelled: Arc<AtomicBool>,
    container_upgrade: Option<crate::targets::RetainedContainer>,
    settings: Option<mj_core::state::ContainerSettingsChange>,
) -> Result<SessionRestartIntent> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("begin_session_restart", move |connection| {
        ensure!(
            !cancelled.load(Ordering::Acquire),
            "Restart was cancelled before its durable intent was recorded"
        );
        let tx = connection.transaction()?;
        let existing = load_session_restart_with(&tx, &session_id)?;
        if let Some(intent) = existing {
            ensure!(
                intent.container_upgrade == container_upgrade,
                "another Restart or container upgrade already owns this session"
            );
            tx.commit()?;
            return Ok(intent);
        }
        state_io::load_session_with(&tx, &session_id, &state_io::configured_sessions_root())?
            .with_context(|| format!("unknown session {session_id}"))?;
        // A Restart never acquires replacement authority from an image or
        // settings mismatch, including an acknowledgment sent by an old client.
        ensure!(
            !cancelled.load(Ordering::Acquire),
            "Restart was cancelled before its durable intent was recorded"
        );
        if let Some(settings) = settings {
            sessions::write_container_settings(
                &tx,
                &session_id,
                settings.resource_allocation.as_ref(),
                &settings.mounts,
                &Utc::now().to_rfc3339(),
            )?;
        }
        tx.execute(
            "INSERT INTO session_restart_intents(session_id, operation_id, phase, updated_at, container_upgrade_json)
             VALUES (?1, ?2, 'stopping', ?3, ?4)",
            params![session_id, operation_id, Utc::now().to_rfc3339(), container_upgrade.as_ref().map(serde_json::to_string).transpose()?],
        )?;
        tx.commit()?;
        Ok(SessionRestartIntent {
            session_id,
            operation_id,
            phase: SessionRestartPhase::Stopping,
            checkpoint_sha256: None,
            handoff: None,
            checkpoint_started: false,
            container_recreation_acknowledged: false,
            automatic: false,
            container_upgrade,
        })
    })
}

pub fn load_restart_and_session(
    session_id: &str,
) -> Result<Option<(SessionRestartIntent, SessionRecord)>> {
    let mut connection = open_reader(&database_path())?;
    let snapshot = connection.transaction()?;
    let Some(intent) = load_session_restart_with(&snapshot, session_id)? else {
        return Ok(None);
    };
    let session =
        state_io::load_session_with(&snapshot, session_id, &state_io::configured_sessions_root())?
            .context("Restart session is missing")?;
    Ok(Some((intent, session)))
}

pub fn load_session_restarts() -> Result<Vec<SessionRestartIntent>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT session_id, operation_id, phase, checkpoint_sha256, checkpoint_started, container_recreation_acknowledged, automatic, container_upgrade_json, handoff_json
         FROM session_restart_intents ORDER BY session_id",
    )?;
    statement
        .query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, Option<String>>(3)?,
                row.get::<_, bool>(4)?,
                row.get::<_, bool>(5)?,
                row.get::<_, bool>(6)?,
                row.get::<_, Option<String>>(7)?,
                row.get::<_, Option<String>>(8)?,
            ))
        })?
        .map(|row| {
            let (
                session_id,
                operation_id,
                phase,
                checkpoint_sha256,
                checkpoint_started,
                container_recreation_acknowledged,
                automatic,
                container_upgrade_json,
                handoff_json,
            ) = row?;
            Ok(SessionRestartIntent {
                session_id,
                operation_id,
                phase: SessionRestartPhase::parse(&phase)?,
                checkpoint_sha256,
                handoff: handoff_json
                    .map(|json| serde_json::from_str(&json))
                    .transpose()?,
                checkpoint_started,
                container_recreation_acknowledged,
                automatic,
                container_upgrade: container_upgrade_json
                    .map(|json| serde_json::from_str(&json))
                    .transpose()?,
            })
        })
        .collect()
}

pub fn record_session_restart_checkpoint(
    session_id: &str,
    operation_id: &str,
    checkpoint_sha256: &str,
) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    let checkpoint_sha256 = checkpoint_sha256.to_owned();
    submit_database_write("record_session_restart_checkpoint", move |connection| {
        let changed = connection.execute(
            "UPDATE session_restart_intents SET checkpoint_sha256=?3, updated_at=?4
             WHERE session_id=?1 AND operation_id=?2",
            params![
                session_id,
                operation_id,
                checkpoint_sha256,
                Utc::now().to_rfc3339()
            ],
        )?;
        ensure!(
            changed == 1,
            "session restart ownership changed before checkpoint was recorded"
        );
        Ok(())
    })
}

pub fn mark_session_restart_checkpoint_started(session_id: &str, operation_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write(
        "mark_session_restart_checkpoint_started",
        move |connection| {
            let changed = connection.execute(
                "UPDATE session_restart_intents SET checkpoint_started=1, updated_at=?3
             WHERE session_id=?1 AND operation_id=?2",
                params![session_id, operation_id, Utc::now().to_rfc3339()],
            )?;
            ensure!(
                changed == 1,
                "session restart ownership changed before checkpointing"
            );
            Ok(())
        },
    )
}

pub fn advance_session_restart(
    session_id: &str,
    operation_id: &str,
    phase: SessionRestartPhase,
) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("advance_session_restart", move |connection| {
        let tx = connection.transaction()?;
        let current = load_session_restart_with(&tx, &session_id)?
            .context("session restart intent disappeared")?;
        ensure!(
            current.operation_id == operation_id,
            "session restart ownership changed"
        );
        ensure!(
            current.phase.can_follow(phase),
            "invalid session restart phase transition from {:?} to {:?}",
            current.phase,
            phase
        );
        if phase == SessionRestartPhase::RecreatingContainer {
            ensure!(
                current.container_upgrade.is_none(),
                "explicit replacement requires atomic idle and child admission"
            );
            let session = state_io::load_session_with(
                &tx,
                &session_id,
                &state_io::configured_sessions_root(),
            )?
            .context("session disappeared before Restart recreation")?;
            ensure!(
                current.container_recreation_acknowledged
                    && current.checkpoint_started
                    && current.checkpoint_sha256.is_some()
                    && session
                        .checkpoint
                        .as_ref()
                        .map(|checkpoint| checkpoint.sha256.as_str())
                        == current.checkpoint_sha256.as_deref(),
                "Restart recreation requires its own sealed checkpoint"
            );
            ensure!(
                matches!(
                    session.state,
                    SessionState::Closing
                        | SessionState::Destroying
                        | SessionState::Error
                        | SessionState::Stopped
                        | SessionState::Provisioning
                ),
                "Restart recreation cannot remove an unsealed live session"
            );
        }
        tx.execute(
            "UPDATE session_restart_intents SET phase=?3, updated_at=?4
             WHERE session_id=?1 AND operation_id=?2",
            params![
                session_id,
                operation_id,
                phase.as_str(),
                Utc::now().to_rfc3339()
            ],
        )?;
        tx.commit()?;
        Ok(())
    })
}

/// Retain the settings lock while cancellation unwinds, but never recover
/// accepted cancellation as another Restart after a daemon crash.
pub fn request_session_restart_cancel(session_id: &str, operation_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("request_session_restart_cancel", move |connection| {
        let current = load_session_restart_with(connection, &session_id)?;
        ensure!(
            !current
                .as_ref()
                .is_some_and(|intent| intent.operation_id == operation_id
                    && intent.container_upgrade.is_some()
                    && intent.phase == SessionRestartPhase::RecreatingContainer),
            "container replacement already started and cannot be cancelled"
        );
        connection.execute("UPDATE session_restart_intents SET phase='cancel_requested', updated_at=?3 WHERE session_id=?1 AND operation_id=?2",
            params![session_id, operation_id, Utc::now().to_rfc3339()])?;
        Ok(())
    })
}

/// A cancelled Restart must not become an ordinary pending suspension on
/// startup: retain its environment and settle the recovery row atomically.
pub fn recover_cancelled_session_restart(session_id: &str, operation_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("recover_cancelled_session_restart", move |connection| {
        let tx = connection.transaction()?;
        let current = load_session_restart_with(&tx, &session_id)?;
        if current.as_ref().is_some_and(|intent| {
            intent.operation_id == operation_id
                && intent.phase == SessionRestartPhase::CancelRequested
        }) {
            if let Some(mut session) = state_io::load_session_with(
                &tx,
                &session_id,
                &state_io::configured_sessions_root(),
            )? && session.state == SessionState::Closing
            {
                session.state = SessionState::Error;
                session.last_error = Some("Restart was cancelled; the environment was retained. Restart or suspend to continue.".into());
                session.updated_at = Utc::now().to_rfc3339();
                state_io::update_lifecycle_fields(&tx, &session)?;
            }
            tx.execute(
                "DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2",
                params![session_id, operation_id],
            )?;
            tx.execute(
                "DELETE FROM session_suspend_generations WHERE session_id=?1",
                [&session_id],
            )?;
        }
        tx.commit()?;
        Ok(())
    })
}

pub fn finish_session_restart(session_id: &str, operation_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("finish_session_restart", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let removed = tx.execute(
            "DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2",
            params![session_id, operation_id],
        )?;
        if removed == 1 {
            tx.execute(
                "DELETE FROM session_suspend_generations WHERE session_id=?1",
                [&session_id],
            )?;
        }
        tx.commit()?;
        Ok(())
    })
}

/// Finish the in-place restore and release its final generation together.
pub fn complete_session_restart(session_id: &str, operation_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("complete session restart", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let removed = tx.execute(
            "DELETE FROM session_restart_intents WHERE session_id=?1 AND operation_id=?2",
            params![session_id, operation_id],
        )?;
        ensure!(removed == 1, "Restart intent changed before completion");
        tx.execute(
            "DELETE FROM session_suspend_generations WHERE session_id=?1",
            [&session_id],
        )?;
        tx.commit()?;
        Ok(())
    })
}

pub fn cancel_session_restart(session_id: &str) -> Result<()> {
    let session_id = session_id.to_owned();
    submit_database_write("cancel_session_restart", move |connection| {
        connection.execute(
            "DELETE FROM session_restart_intents WHERE session_id=?1",
            [session_id],
        )?;
        Ok(())
    })
}

pub(super) fn load_session_restart_with(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<SessionRestartIntent>> {
    let row = connection
        .query_row(
            "SELECT operation_id, phase, checkpoint_sha256, checkpoint_started, container_recreation_acknowledged, automatic, container_upgrade_json, handoff_json
         FROM session_restart_intents WHERE session_id=?1",
            [session_id],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, Option<String>>(2)?,
                    row.get::<_, bool>(3)?,
                    row.get::<_, bool>(4)?,
                    row.get::<_, bool>(5)?,
                    row.get::<_, Option<String>>(6)?,
                    row.get::<_, Option<String>>(7)?,
                ))
            },
        )
        .optional()?;
    row.map(
        |(
            operation_id,
            phase,
            checkpoint_sha256,
            checkpoint_started,
            container_recreation_acknowledged,
            automatic,
            container_upgrade_json,
            handoff_json,
        )| {
            Ok(SessionRestartIntent {
                session_id: session_id.to_owned(),
                operation_id,
                phase: SessionRestartPhase::parse(&phase)?,
                checkpoint_sha256,
                handoff: handoff_json
                    .map(|json| serde_json::from_str(&json))
                    .transpose()?,
                checkpoint_started,
                container_recreation_acknowledged,
                automatic,
                container_upgrade: container_upgrade_json
                    .map(|json| serde_json::from_str(&json))
                    .transpose()?,
            })
        },
    )
    .transpose()
}

/// Persist the immutable prepared image before stopping the source.
pub fn prepare_container_upgrade(
    session_id: &str,
    operation_id: &str,
    plan: crate::targets::RetainedContainer,
) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("prepare_container_upgrade", move |connection| {
        let changed = connection.execute("UPDATE session_restart_intents SET container_upgrade_json=?3 WHERE session_id=?1 AND operation_id=?2 AND phase IN ('stopping','recreating_container') AND container_upgrade_json IS NOT NULL", params![session_id, operation_id, serde_json::to_string(&plan)?])?;
        ensure!(
            changed == 1,
            "container upgrade ownership changed during preparation"
        );
        Ok(())
    })
}

/// Whether a member of the parent's environment is recreating its container.
/// Child startup and replacement share the database writer's decision: a
/// parked child's stale target cannot be woken after replacement commits.
pub(super) fn container_parent_upgrading(connection: &Connection, member: &str) -> Result<bool> {
    Ok(environment_peers(connection, member)?
        .iter()
        .any(|peer| peer.upgrade_phase.as_deref() == Some("recreating_container")))
}

pub(super) fn ensure_container_parent_available(
    connection: &Connection,
    member: &str,
) -> Result<()> {
    if container_parent_upgrading(connection, member)? {
        return Err(mj_core::state::borrow_machine::BorrowRefusal::ContainerUpgrading.into());
    }
    Ok(())
}

/// An environment replacement may boot its own worker before releasing its
/// intent. Other members of the environment must wait for that release.
pub(super) fn ensure_no_peer_container_upgrade(
    connection: &Connection,
    session_id: &str,
) -> Result<()> {
    ensure!(
        !environment_peers(connection, session_id)?
            .iter()
            .any(|peer| peer.id != session_id && peer.upgrade_phase.is_some()),
        "the container is being upgraded; retry after it reconnects"
    );
    Ok(())
}

struct EnvironmentPeer {
    id: String,
    state: SessionState,
    has_target: bool,
    restarting_worker: bool,
    kind: Option<String>,
    upgrade_phase: Option<String>,
}

/// Operational sessions currently bound to the same environment as the member.
pub fn bound_environment_member_ids(member: &str) -> Result<Vec<String>> {
    let connection = open_reader(&database_path())?;
    Ok(environment_peers(&connection, member)?
        .into_iter()
        .map(|peer| peer.id)
        .collect())
}

fn environment_peers(connection: &Connection, member: &str) -> Result<Vec<EnvironmentPeer>> {
    let mut peers = connection.prepare(
        "SELECT s.session_id, s.state, t.session_id IS NOT NULL,
                json_extract(c.record_json, '$.kind'), r.phase, w.session_id IS NOT NULL
         FROM environment_bindings b
         JOIN environment_bindings p ON p.environment_id = b.environment_id
         JOIN sessions s ON s.session_id = p.session_id
         LEFT JOIN session_targets t ON t.session_id = p.session_id
         LEFT JOIN subagent_sessions c ON c.child_session_id = p.session_id
         LEFT JOIN session_restart_intents r
             ON r.session_id = p.session_id AND r.container_upgrade_json IS NOT NULL
         LEFT JOIN worker_restart_intents w ON w.session_id = p.session_id
         WHERE b.session_id = ?1
         ORDER BY p.session_id",
    )?;
    Ok(peers
        .query_map([member], |row| {
            Ok(EnvironmentPeer {
                id: row.get(0)?,
                state: stored_session_state(&row.get::<_, String>(1)?),
                has_target: row.get(2)?,
                kind: row.get(3)?,
                upgrade_phase: row.get(4)?,
                restarting_worker: row.get(5)?,
            })
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?)
}

#[derive(Debug, PartialEq, Eq)]
pub enum ContainerUpgradeCommit {
    Committed,
    /// Descriptions captured by the same transaction that refused replacement.
    Waiting(Vec<String>),
}

impl ContainerUpgradeCommit {
    #[doc(hidden)]
    pub fn is_committed(&self) -> bool {
        matches!(self, Self::Committed)
    }
}

pub fn try_commit_container_upgrade(
    session_id: &str,
    operation_id: &str,
) -> Result<ContainerUpgradeCommit> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    submit_database_write("commit container upgrade", move |connection| {
        let tx = connection.transaction()?;
        let intent = load_session_restart_with(&tx, &session_id)?
            .context("container upgrade intent disappeared")?;
        ensure!(
            intent.operation_id == operation_id
                && intent.container_upgrade.is_some()
                && matches!(
                    intent.phase,
                    SessionRestartPhase::Stopping | SessionRestartPhase::RecreatingContainer
                ),
            "container upgrade ownership changed or cancellation was accepted"
        );
        let peers = environment_peers(&tx, &session_id)?;
        let mut blockers = Vec::new();
        let mut pending_delegation = false;
        for peer in peers {
            if super::session_move::load_move_operation_with(&tx, &peer.id)?
                .is_some_and(|operation| operation.is_active())
            {
                blockers.push(format!("moving session {}", peer.id));
            }
            if peer.id != session_id
                && (peer.restarting_worker
                    || (peer.state != SessionState::Parked
                        && (peer.state.has_live_worker() || peer.has_target)))
            {
                let kind = peer.kind.as_deref().unwrap_or("child");
                blockers.push(format!("{kind} session {} ({:?})", peer.id, peer.state));
            }
            pending_delegation |=
                super::delegation::has_pending_mutating_delegations_with(&tx, &peer.id)?;
        }
        if pending_delegation {
            blockers.push("accepted delegation requests".into());
        }
        if !blockers.is_empty() {
            return Ok(ContainerUpgradeCommit::Waiting(blockers));
        }
        tx.execute("UPDATE session_restart_intents SET phase='recreating_container', updated_at=?3 WHERE session_id=?1 AND operation_id=?2", params![session_id, operation_id, Utc::now().to_rfc3339()])?;
        tx.commit()?;
        Ok(ContainerUpgradeCommit::Committed)
    })
}

/// The retained-container intent is the sole authority over its environment,
/// including after an engine failure or daemon replacement.
pub fn container_upgrade_owns_target(session_id: &str) -> Result<bool> {
    let reader = open_reader(&database_path())?;
    container_upgrade_owns_target_with(&reader, session_id)
}

pub(super) fn container_upgrade_owns_target_with(
    connection: &Connection,
    session_id: &str,
) -> Result<bool> {
    Ok(environment_peers(connection, session_id)?
        .iter()
        .any(|peer| peer.upgrade_phase.is_some()))
}

/// The Restart owns its handoff before the relay can be sealed. Its digest and
/// archive reference change in one database-writer decision.
pub fn record_session_restart_handoff(
    session_id: &str,
    operation_id: &str,
    handoff: &CheckpointMetadata,
) -> Result<()> {
    let session_id = session_id.to_owned();
    let operation_id = operation_id.to_owned();
    let handoff = handoff.clone();
    submit_database_write("record_session_restart_handoff", move |connection| {
        let changed = connection.execute(
            "UPDATE session_restart_intents SET handoff_json=?3, checkpoint_sha256=?4, updated_at=?5 WHERE session_id=?1 AND operation_id=?2",
            params![session_id, operation_id, serde_json::to_string(&handoff)?, handoff.sha256, Utc::now().to_rfc3339()],
        )?;
        ensure!(
            changed == 1,
            "Restart ownership changed before its handoff was recorded"
        );
        Ok(())
    })
}

pub fn load_session_restart(session_id: &str) -> Result<Option<SessionRestartIntent>> {
    let connection = open_reader(&database_path())?;
    load_session_restart_with(&connection, session_id)
}
