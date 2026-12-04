//! Construct a restore seed from the durable projection and a mirror cut.
use std::path::Path;

use anyhow::{Context, Result, ensure};
use mj_core::archive::{CanonicalMailbox, CanonicalSessionSnapshot};
use mj_core::relay::{
    NativeSessionUse, RelayCommandKind, RelayEvent, RelayObservation, SyncWorkerFields,
};
use mj_core::state::{MaterializedExecutionState, TranscriptBody};

pub struct MirrorCanonical {
    pub canonical: CanonicalSessionSnapshot,
    pub settled_interrupted_turn: bool,
    pub settled_sealed_cut: bool,
    pub evidence_downgraded: bool,
    pub seed_mailbox: CanonicalMailbox,
    pub dropped_mailbox_keys: Vec<String>,
}

pub(in crate::controller) fn restore_queue(
    queued_prompts: &mut Vec<mj_core::archive::CanonicalQueuedPrompt>,
    wake_prompts: &std::collections::BTreeMap<String, Vec<serde_json::Value>>,
) -> std::collections::HashSet<String> {
    let mut dropped_wakes = std::collections::HashSet::new();
    queued_prompts.retain_mut(|queued| {
        if !mj_core::continuation::carries_mailbox_wake(&queued.command_id)
            || !queued.content.is_empty()
        {
            return true;
        }
        if let Some(prompt) = wake_prompts
            .get(&queued.command_id)
            .filter(|prompt| !prompt.is_empty())
        {
            queued.content = prompt.clone();
            true
        } else {
            dropped_wakes
                .insert(mj_core::continuation::carried_command(&queued.command_id).to_owned());
            false
        }
    });
    dropped_wakes
}

pub(in crate::controller) fn read_mirror_worker_fields(
    session_dir: &Path,
    manifest: &mj_checkpoint::mirror::Manifest,
) -> Result<SyncWorkerFields> {
    let file = manifest
        .files
        .iter()
        .find(|file| file.path == "fields.json")
        .context("mirror worker fields are missing")?;
    let fields: SyncWorkerFields = serde_json::from_reader(
        mj_checkpoint::mirror::open_published_file(session_dir, file)?,
    )
    .context("read mirror worker fields")?;
    ensure!(
        fields.ordinal == manifest.worker_fields_ordinal,
        "mirror worker fields ordinal differs from manifest"
    );
    Ok(fields)
}

/// The caller holds the session sync slot and lifecycle admission throughout restore.
#[cfg(test)]
pub fn prepare_mirror_canonical(
    session_id: &str,
    session_dir: &Path,
    manifest: &mj_checkpoint::mirror::Manifest,
) -> Result<MirrorCanonical> {
    let fields = read_mirror_worker_fields(session_dir, manifest)?;
    prepare_mirror_canonical_with_fields(session_id, fields, None)
}

pub(in crate::controller) fn prepare_mirror_canonical_with_fields(
    session_id: &str,
    fields: SyncWorkerFields,
    verified_generation: Option<i64>,
) -> Result<MirrorCanonical> {
    let mut projection = crate::database::load_materialized_session(session_id)?
        .context("mirror session projection is missing")?;
    let evidence_downgraded = projection.applied_event_ordinal > fields.ordinal;
    let active = projection.active_turn.as_ref();
    let interrupted = active.is_some();
    let orphaned = projection.transcript.iter().any(|item| match &item.body {
        TranscriptBody::Agent {
            streaming: true, ..
        }
        | TranscriptBody::Thought {
            streaming: true, ..
        } => true,
        TranscriptBody::Tool { call, .. } => {
            matches!(
                call.raw_status().unwrap_or("pending"),
                "pending" | "in_progress"
            ) && call.terminal_ids().is_empty()
        }
        _ => false,
    });
    // Restart's cut-checked Close proves no work started since the held cut.
    // Settle it only for the verified generation owned by this lifecycle.
    let sealed_cut = matches!(projection.execution, MaterializedExecutionState::Closed)
        && !interrupted
        && !orphaned
        && matches!(crate::database::load_suspend_generation(session_id)?,
            Some(crate::database::SuspendGeneration::Published { generation, .. }) if Some(generation) == verified_generation);
    let observation = if let Some(turn) = active {
        Some(RelayObservation::CommandInterrupted {
            command_id: turn
                .steered_into
                .clone()
                .unwrap_or_else(|| turn.command_id.clone()),
            command: RelayCommandKind::Prompt,
            message: "the target was lost".into(),
            reason: Some(mj_core::event_outcome::OutcomeReason::WorkerRestarted),
            continuation_id: None,
        })
    } else if matches!(
        projection.execution,
        MaterializedExecutionState::Running { .. }
    ) || orphaned
    {
        Some(RelayObservation::SessionRestarted)
    } else {
        None
    };
    if let Some(observation) = observation {
        let mut event = RelayEvent {
            format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
            ordinal: projection.applied_event_ordinal + 1,
            previous_digest: projection.applied_event_digest.clone(),
            digest: String::new(),
            recorded_at_ms: chrono::Utc::now()
                .timestamp_millis()
                .max(projection.last_activity_at_ms.unwrap_or_default()),
            command_id: None,
            observation,
        };
        event.digest = mj_core::relay::relay_event_digest(&event)?;
        let projected = mj_transcript::projection::project_relay_event(&projection, &event)?;
        ensure!(
            matches!(
                crate::database::apply_projection_event(
                    session_id,
                    event.ordinal,
                    &event.previous_digest,
                    &event.digest,
                    &projected.mutation
                )?,
                mj_core::storage::ProjectionApplyOutcome::Applied
            ),
            "projection changed while settling mirror restore"
        );
        mj_transcript::projection::apply_committed_projection_event(
            &mut projection,
            &event,
            projected.mutation,
        )?;
    }
    let mut canonical =
        mj_transcript::projection::canonical_session_from_materialized_owned(projection)?;
    if sealed_cut {
        canonical.session.execution = mj_core::archive::CanonicalExecutionState::Idle;
    }
    canonical.assessment_state = fields.assessment_state;
    canonical.notification_stack = fields.notification_stack;
    canonical.native_use_evidence = fields.native_use_evidence;
    if evidence_downgraded && let Some(evidence) = &mut canonical.native_use_evidence {
        evidence.usage = NativeSessionUse::Unknown;
    }
    canonical.pending_prompt_context = fields.pending_prompt_context;
    let dropped_wakes = restore_queue(&mut canonical.queued_prompts, &fields.mailbox.wake_prompts);
    let seed_mailbox = fields.mailbox.mailbox;
    let dropped_mailbox_keys = if dropped_wakes.is_empty() {
        Vec::new()
    } else {
        crate::database::projected_mailbox_deliveries(session_id)?
            .into_iter()
            .filter(|delivery| {
                delivery
                    .carrier_command_id
                    .as_ref()
                    .is_some_and(|id| dropped_wakes.contains(id))
            })
            .filter(|delivery| {
                !seed_mailbox
                    .delivered_event_keys
                    .contains_key(&delivery.event_key)
                    && !seed_mailbox
                        .pending_events
                        .iter()
                        .any(|event| event.key == delivery.event_key)
            })
            .map(|delivery| delivery.event_key)
            .collect()
    };
    canonical.mailbox = (!seed_mailbox.is_empty()).then(|| seed_mailbox.clone());
    Ok(MirrorCanonical {
        canonical,
        settled_interrupted_turn: interrupted,
        settled_sealed_cut: sealed_cut,
        evidence_downgraded,
        seed_mailbox,
        dropped_mailbox_keys,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use agent_client_protocol::v1::schema::{ContentBlock, ContentChunk, SessionUpdate, ToolCall};
    use mj_core::relay::{NativeSessionUseEvidence, RelayCommand};
    use mj_core::state::{MaterializedSession, State};

    fn apply(projection: &mut MaterializedSession, observation: RelayObservation) {
        let mut event = RelayEvent {
            format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
            ordinal: projection.applied_event_ordinal + 1,
            previous_digest: projection.applied_event_digest.clone(),
            digest: String::new(),
            recorded_at_ms: 100,
            command_id: None,
            observation,
        };
        event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
        let mutation = mj_transcript::projection::project_relay_event(projection, &event)
            .unwrap()
            .mutation;
        mj_transcript::projection::apply_committed_projection_event(projection, &event, mutation)
            .unwrap();
    }

    // Hard-won: #1594: a queued mailbox wake without inline content could not be restored.
    #[test]
    fn mirror_canonical_restore_settlement_and_fields() {
        const CHILD: &str = "MJ_MIRROR_CANONICAL_TEST_CHILD";
        if std::env::var_os(CHILD).is_none() {
            let dir = tempfile::tempdir().unwrap();
            let name = format!(
                "{}::mirror_canonical_restore_settlement_and_fields",
                module_path!()
                    .strip_prefix("mj_controller::")
                    .unwrap_or(module_path!())
            );
            crate::controller::test_support::IsolatedTest::new(name)
                .env(CHILD, "1")
                .isolated_store(dir.path())
                .run();
            return;
        }
        let _writer = crate::database::install_isolated_test_writer();
        let dir = tempfile::tempdir().unwrap();
        for (id, kind, stale) in [
            ("user", 0, true),
            ("autonomous", 1, false),
            ("idle", 2, false),
            ("wake", 3, true),
            ("wake-with-prompt", 4, false),
        ] {
            let session = crate::controller::test_support::checkpoint_test_session(id);
            let mut state = State::default();
            state.sessions.insert(id.into(), session);
            crate::database::save_state(&state).unwrap();
            let mut projection = MaterializedSession::empty(id);
            if kind >= 3 {
                crate::database::save_materialized_session(&projection).unwrap();
                let message = mj_core::mailbox::MailboxEvent {
                    key: "late".into(),
                    source: "source".into(),
                    wake: true,
                    created_at_ms: 1,
                    body: mj_core::mailbox::MailboxEventBody::OperatorAway {
                        request: "away".into(),
                    },
                };
                let mut event = RelayEvent {
                    format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
                    ordinal: 1,
                    previous_digest: projection.applied_event_digest.clone(),
                    digest: String::new(),
                    recorded_at_ms: 100,
                    command_id: None,
                    observation: RelayObservation::CommandQueued {
                        command_id: "mailbox-wake-late".into(),
                        command: RelayCommand::MailboxWake {
                            events: vec![message],
                        },
                        created_at_ms: 100,
                        insert_at_front: false,
                    },
                };
                event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
                let mutation = mj_transcript::projection::project_relay_event(&projection, &event)
                    .unwrap()
                    .mutation;
                crate::database::apply_projection_event(
                    id,
                    event.ordinal,
                    &event.previous_digest,
                    &event.digest,
                    &mutation,
                )
                .unwrap();
                mj_transcript::projection::apply_committed_projection_event(
                    &mut projection,
                    &event,
                    mutation,
                )
                .unwrap();
            }
            if kind == 0 {
                apply(
                    &mut projection,
                    RelayObservation::CommandQueued {
                        command_id: "prompt".into(),
                        command: RelayCommand::Prompt {
                            prompt: vec![ContentBlock::from("work")],
                        },
                        created_at_ms: 100,
                        insert_at_front: false,
                    },
                );
                apply(
                    &mut projection,
                    RelayObservation::CommandStarted {
                        command_id: "prompt".into(),
                        started_at_ms: 100,
                    },
                );
            } else if kind == 1 {
                apply(
                    &mut projection,
                    RelayObservation::HarnessTurnStarted { started_at_ms: 100 },
                );
            }
            if kind < 2 {
                apply(
                    &mut projection,
                    RelayObservation::SessionUpdate {
                        update: Box::new(SessionUpdate::ToolCall(ToolCall::new("tool", "work"))),
                    },
                );
                apply(
                    &mut projection,
                    RelayObservation::SessionUpdate {
                        update: Box::new(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                            ContentBlock::from("unfinished"),
                        ))),
                    },
                );
            }
            crate::database::save_materialized_session(&projection).unwrap();
            let mut mailbox = CanonicalMailbox::default();
            mailbox.delivered_event_keys.insert("delivered".into(), 1);
            mailbox.pending_events.push(mj_core::mailbox::MailboxEvent {
                key: "pending".into(),
                source: "source".into(),
                wake: false,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::OperatorAway {
                    request: "away".into(),
                },
            });
            let ordinal = projection.applied_event_ordinal - u64::from(stale);
            let fields = SyncWorkerFields {
                ordinal,
                assessment_state: None,
                notification_stack: None,
                mailbox: mj_core::relay::CheckpointMailboxRead {
                    mailbox: mailbox.clone(),
                    wake_prompts: if kind == 4 {
                        [(
                            "mailbox-wake-late".into(),
                            vec![serde_json::json!({"type": "text", "text": "wake prompt"})],
                        )]
                        .into_iter()
                        .collect()
                    } else {
                        Default::default()
                    },
                },
                native_use_evidence: Some(NativeSessionUseEvidence {
                    version: 1,
                    native_session_id: "native".into(),
                    opened_ordinal: Some(0),
                    usage: NativeSessionUse::Unused,
                }),
                pending_prompt_context: None,
            };
            let bytes = serde_json::to_vec(&fields).unwrap();
            std::fs::write(dir.path().join("fields.json"), &bytes).unwrap();
            let manifest = mj_checkpoint::mirror::Manifest {
                repositories_covered: Vec::new(),
                primary_repository: None,
                files: vec![mj_checkpoint::mirror::ManifestFile {
                    path: "fields.json".into(),
                    sync_type: mj_core::relay::SyncType::WholeFile,
                    inode: None,
                    storage: "fields.json".into(),
                    len: bytes.len() as u64,
                    sha256: None,
                    chunk_hashes: vec![],
                    tail_sha256: None,
                    page_size: None,
                    page_hashes: vec![],
                    patches: vec![],
                }],
                worker_fields_ordinal: ordinal,
                trigger: "test".into(),
                git: mj_core::relay::GitCapture::Borrowed,
                git_ordinal: None,
                git_ordinals: Default::default(),
                retained_checkouts: Default::default(),
                git_capture_times: None,
                history_only: false,
                git_notices: vec![],
            };
            let result = prepare_mirror_canonical(id, dir.path(), &manifest).unwrap();
            result.canonical.validate().unwrap();
            assert_eq!(result.seed_mailbox, mailbox);
            assert_eq!(
                result.dropped_mailbox_keys,
                if kind == 3 {
                    vec!["late".to_owned()]
                } else {
                    vec![]
                }
            );
            if kind == 3 {
                assert!(result.canonical.queued_prompts.is_empty());
            }
            if kind == 4 {
                assert_eq!(result.canonical.queued_prompts.len(), 1);
                assert_eq!(
                    result.canonical.queued_prompts[0].content,
                    vec![serde_json::json!({"type": "text", "text": "wake prompt"})]
                );
            }
            assert_eq!(result.evidence_downgraded, stale);
            assert_eq!(
                result.canonical.native_use_evidence.unwrap().usage,
                if stale {
                    NativeSessionUse::Unknown
                } else {
                    NativeSessionUse::Unused
                }
            );
            assert_eq!(result.settled_interrupted_turn, kind == 0);
            let saved = crate::database::load_materialized_session(id)
                .unwrap()
                .unwrap();
            assert_eq!(
                saved.applied_event_ordinal,
                projection.applied_event_ordinal + u64::from(kind < 2)
            );
            if kind == 0 {
                assert!(saved.transcript.iter().any(|item| {
                    item.stable_id
                        .starts_with(mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX)
                }));
            }
            if kind < 2 {
                let tool = saved
                    .transcript
                    .iter()
                    .find(|item| item.stable_id == "tool:tool")
                    .unwrap();
                let TranscriptBody::Tool { call, .. } = &tool.body else {
                    panic!("missing tool")
                };
                assert_eq!(call.raw_status(), Some("failed"));
            }
            let retry = prepare_mirror_canonical(id, dir.path(), &manifest).unwrap();
            retry.canonical.validate().unwrap();
            assert_eq!(retry.canonical.event_frontier, saved.applied_event_ordinal);
        }
        let id = "sealed-restart";
        let mut session = crate::controller::test_support::checkpoint_test_session(id);
        session.state = mj_core::state::SessionState::Closing;
        let mut state = State::default();
        state.sessions.insert(id.into(), session);
        crate::database::save_state(&state).unwrap();
        let mut projection = MaterializedSession::empty(id);
        projection.execution = MaterializedExecutionState::Closed;
        crate::database::save_materialized_session(&projection).unwrap();
        crate::database::publish_generation(id, 1, 0, "cut", "{}", false).unwrap();
        crate::database::record_suspend_generation(id, 1, false).unwrap();
        let fields = SyncWorkerFields {
            ordinal: 0,
            assessment_state: None,
            notification_stack: None,
            mailbox: mj_core::relay::CheckpointMailboxRead {
                mailbox: Default::default(),
                wake_prompts: Default::default(),
            },
            native_use_evidence: None,
            pending_prompt_context: None,
        };
        let wrong = prepare_mirror_canonical_with_fields(id, fields.clone(), Some(2)).unwrap();
        assert!(wrong.canonical.validate().is_err());
        let sealed = prepare_mirror_canonical_with_fields(id, fields, Some(1)).unwrap();
        sealed.canonical.validate().unwrap();
        assert_eq!(
            sealed.canonical.session.execution,
            mj_core::archive::CanonicalExecutionState::Idle
        );
    }
}
