use std::cell::{Cell, RefCell};
use std::collections::BTreeMap;
#[cfg(unix)]
use std::path::Path;
use std::path::PathBuf;
#[cfg(unix)]
use std::time::Duration;

#[cfg(unix)]
use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
// `anyhow::Error::context` is inherent; only the Unix-only `Option`/`Result`
// calls need the trait in scope.
#[cfg(unix)]
use anyhow::Context;
use anyhow::Result;

use crate::controller::restore_session_after_persistence_failure;
#[cfg(unix)]
use crate::controller::test_support::IsolatedTest;
use crate::controller::test_support::{checkpoint_test_session, write_checkpoint_gate_archive};
#[cfg(unix)]
use crate::session_manager::{ManagedSessionHandle, new_command_id};
#[cfg(unix)]
use crate::targets::ProcessExecutor;
use crate::worker_client::RelayTransportDead;
#[cfg(unix)]
use mj_checkpoint::archive::verify_archive_streaming;
use mj_checkpoint::archive::{BundleManifest, TargetManifest};
use mj_checkpoint::checkpoint::{
    CHECKPOINT_STAGING_PROTOCOL_VERSION, CheckpointExportSpec, CheckpointPackSpecRef,
};
#[cfg(unix)]
use mj_core::config::{Config, HarnessProfile, ProjectBundle, ProjectRepository, TargetTemplate};
#[cfg(unix)]
use mj_core::state::TargetLocator;
use mj_core::state::{
    CheckpointMetadata, ManagedSessionSnapshot, MaterializedSession, SessionState, State,
};
use mj_transcript::projection::canonical_session_from_materialized_owned as canonical_session_from_materialized;

#[cfg(unix)]
use crate::targets::ProvisionStage;
use crate::targets::{self, CommandExecutor, CommandOutput, CommandSpec};
#[cfg(unix)]
use mj_core::relay::RelayCommand;
use mj_core::relay::{RelayCursor, RelayExecutionState};

pub(crate) use super::stand_in::*;
use super::*;

/// Build the layout for a managed-worktree session whose worktree holds one
/// commit of its own, and return the capture along with the commits it has
/// to distinguish.
fn managed_worktree_export_capture(
    clear_recorded_base: bool,
) -> (CheckpointRepositoryCapture, String, String) {
    let session_id = "2123456789abcdef0123456789abcdef";
    let repository = crate::controller::test_support::committed_repository();
    let mut session =
        crate::controller::test_support::managed_worktree_session(repository.path(), session_id);
    let creation_commit =
        crate::controller::test_support::test_git(repository.path(), &["rev-parse", "HEAD"]);
    if clear_recorded_base {
        session.managed_worktree.as_mut().unwrap().base_commit = None;
    }

    let worktree_root = session
        .managed_worktree
        .as_ref()
        .unwrap()
        .worktree_root
        .clone();
    std::fs::write(worktree_root.join("session.txt"), "work\n").unwrap();
    crate::controller::test_support::test_git(&worktree_root, &["add", "."]);
    crate::controller::test_support::test_git(&worktree_root, &["commit", "-m", "session work"]);
    let worktree_head =
        crate::controller::test_support::test_git(&worktree_root, &["rev-parse", "HEAD"]);

    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: PathBuf::from("/home/dev/.local/share/hel/workers/session"),
    }));
    let mut state = State::default();
    state.sessions.insert(session_id.into(), session);
    state
        .environment_owners
        .insert(session_id.into(), session_id.into());
    let controller = Controller {
        config: crate::controller::test_support::resume_compatibility_config(),
        state,
    };

    let mut layout = controller
        .session_export_layout(session_id, &targets::ProcessExecutor)
        .unwrap();
    (
        layout.repositories.remove(0).capture,
        creation_commit,
        worktree_head,
    )
}

/// A bare local session may run in a plain folder. Its checkpoint records the
/// directory but claims no Git state, so a restore can never rewrite or check
/// out the user's own files there.
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a bare project directory runs mkdir and requires POSIX paths"
)]
fn a_plain_project_directory_is_captured_without_git() {
    let directory = tempfile::tempdir().unwrap();
    std::fs::write(directory.path().join("todo.md"), "# todo\n").unwrap();
    // Accepting the folder is what records it as plain; the layout reads that
    // record rather than asking Git again.
    let resolved =
        mj_core::repository::resolve_local_directory(directory.path(), &targets::ProcessExecutor)
            .unwrap();
    assert!(resolved.plain_directory);
    let project = crate::project_catalog::directory_snapshot(&resolved);
    assert!(
        project
            .plain_directories
            .contains(&project.bundle.primary_repo),
        "accepting a plain folder records it as one"
    );
    let mut plain = crate::controller::test_support::checkpoint_test_session(
        "3123456789abcdef0123456789abcdef",
    );
    let session_id = plain.id.clone();
    plain.state = SessionState::Stopped;
    plain.target_template_id = "local-bare".into();
    plain.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: PathBuf::from("/home/dev/.local/share/hel/workers/session"),
    }));
    plain.project_directory = Some(directory.path().to_path_buf());
    let mut recorded = project.clone();
    recorded
        .plain_directories
        .insert(recorded.bundle.primary_repo.clone());
    plain.project = Some(recorded.into());
    let mut state = State::default();
    state.sessions.insert(session_id.clone(), plain);
    state
        .environment_owners
        .insert(session_id.clone(), session_id.clone());
    let controller = Controller {
        config: crate::controller::test_support::resume_compatibility_config(),
        state,
    };

    let mut layout = controller
        .session_export_layout(&session_id, &targets::ProcessExecutor)
        .unwrap();
    let repository = layout.repositories.remove(0);
    assert!(matches!(
        repository.capture,
        CheckpointRepositoryCapture::PlainDirectory
    ));
    assert_eq!(
        repository.relative_destination,
        PathBuf::from(directory.path().file_name().unwrap())
    );
    assert!(
        directory.path().join("todo.md").is_file(),
        "reading the layout leaves the folder alone"
    );
}

// Hard-won: 074faa0c0155: managed worktree checkpoints omitted every commit after using the live HEAD as base
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_managed_worktree_checkpoint_bundles_from_the_recorded_base() {
    let (capture, creation_commit, worktree_head) = managed_worktree_export_capture(false);
    let CheckpointRepositoryCapture::DeltaFrom { base_commit } = capture else {
        panic!("a managed worktree must be captured as a delta, got {capture:?}");
    };
    assert_eq!(base_commit, creation_commit);
    assert_ne!(base_commit, worktree_head);
}

// Hard-won: 074faa0c0155: legacy managed worktree checkpoints omitted commits by using the live HEAD as base
#[test]
#[cfg_attr(
    windows,
    ignore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"
)]
fn a_managed_worktree_without_a_recorded_base_uses_its_branch_creation_commit() {
    let (capture, creation_commit, worktree_head) = managed_worktree_export_capture(true);
    let CheckpointRepositoryCapture::DeltaFrom { base_commit } = capture else {
        panic!("a managed worktree must be captured as a delta, got {capture:?}");
    };
    assert_eq!(base_commit, creation_commit);
    assert_ne!(base_commit, worktree_head);
}

#[test]
fn startup_reconciliation_only_removes_unreferenced_controller_checkpoints() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "1123456789abcdef0123456789abcdef";
    let referenced_name =
        format!("{session_id}-7-archive-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.hel.zip");
    let orphan_name = format!("{session_id}-8-archive-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.hel.zip");
    let imported_name = format!("{session_id}.hel.zip");
    for name in [
        &referenced_name,
        &orphan_name,
        &imported_name,
        "notes.hel.zip",
    ] {
        std::fs::write(directory.path().join(name), b"test").unwrap();
    }
    let checkpoint = CheckpointMetadata {
        archive_path: directory.path().join(&referenced_name),
        sha256: "c".repeat(64),
        created_at: "2026-08-12T00:00:00Z".into(),
        event_frontier: 7,
    };

    assert_eq!(
        reconcile_managed_checkpoint_archives_in(directory.path(), [&checkpoint], &[], &[], &[])
            .unwrap(),
        1
    );
    assert!(directory.path().join(referenced_name).exists());
    assert!(!directory.path().join(orphan_name).exists());
    assert!(directory.path().join(imported_name).exists());
    assert!(directory.path().join("notes.hel.zip").exists());
}
/// A snapshot of a session whose checkpoint barrier is open but not yet
/// ready, projected exactly at `cursor`.
fn checkpoint_barrier_snapshot(cursor: &RelayCursor) -> ManagedSessionSnapshot {
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = cursor.ordinal;
    materialized.applied_event_digest = cursor.digest.clone();
    ManagedSessionSnapshot {
        subagent_requests: Default::default(),
        subagent_completions: Default::default(),
        subagent_peer_accepted_requests: Default::default(),
        subagent_queue_error: None,
        window: mj_core::state::ProjectionWindow::of(&materialized),
        materialized,
        latest_credential_sync_signal: None,
        worker_build: None,
        operational: mj_core::relay::RelayOperationalState {
            review_open: false,
            recorded_handbacks: vec![],
            locally_reported_finishes: vec![],
            in_place_move_hold: None,
            assessment: None,
            open_request: None,
            notification_stack: Default::default(),
            notifications_read_through: 0,
            person_input_through: 0,
            work_liveness: None,
            undelivered_mailbox_event_keys: Vec::new(),
            assessment_context: None,
            turn_completion: None,
            continuation: Default::default(),
            relay_protocol_version: Some(mj_core::relay::RELAY_PROTOCOL_VERSION),
            native_agents: Vec::new(),
            steering: None,
            cancelling_prompt_id: None,
            clear_context: false,
            clear_context_started_at_ms: None,
            native_agent_count: 0,
            expected_continuation: None,
            inferred_idle_since_ms: None,
            task_settled_at_ms: None,
            background_needed: None,
            goal: serde_json::from_value(
                serde_json::json!({"known":true,"execution":{"version":1,"status":"idle"}}),
            )
            .unwrap(),
            capacity_retry: None,
            retry_assessment_pending: false,
            authentication_retry_waiting: None,
            jev_rate_limit: None,
            held_login_fingerprint: None,
            authentication_retry_intent: None,
            activity_turn_started_at_ms: None,
            checkpoint_only: false,
            acp_ready: None,
            store_id: None,
            idle_since_ms: None,
            session_id: "session-1".into(),
            execution: RelayExecutionState::Idle,
            latest_ordinal: cursor.ordinal,
            latest_digest: cursor.digest.clone(),
            acknowledged_through: cursor.ordinal,
            acknowledged_digest: cursor.digest.clone(),
            recovery_floor_ordinal: 0,
            recovery_floor_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
            native_session_id: Some("native-session".into()),
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
            agent_capabilities: None,
            agent_info: None,
            runtime: None,
            steering_supported: None,
            mailbox_delivery: None,
            turn_controls: None,
            config_options: Vec::new().into(),
            modes: None,
            available_commands: Vec::new().into(),
            config: BTreeMap::new(),
            active_prompt: None,
            queued_prompts: Vec::new(),
            active_user_shells: Vec::new(),
            active_agent_terminals: Vec::new(),
            checkpoint_barrier: Some("checkpoint-1".into()),
            checkpoint_ready: None,
            harness_preparation: None,
            last_acp_activity_at_ms: None,
            current_step_started_at_ms: None,
            foreground_tool_started_at_ms: None,
            tools_in_flight: Vec::new(),
            activity: None,
            harness_turn: None,
            last_harness_turn_started_ordinal: None,
            background_commands: Vec::new(),
            background_work_known: None,
        }
        .into(),
    }
}
#[test]
fn checkpoint_barrier_is_not_reached_until_its_ready_cursor_is_projected() {
    let cursor = RelayCursor {
        ordinal: 7,
        digest: "a".repeat(64),
    };
    let mut snapshot = checkpoint_barrier_snapshot(&cursor);

    assert!(!checkpoint_barrier_is_ready(&snapshot, "checkpoint-1"));
    snapshot.operational.checkpoint_ready = Some(cursor.clone());
    assert!(checkpoint_barrier_is_ready(&snapshot, "checkpoint-1"));
    validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor).unwrap();
}
#[test]
fn checkpoint_revalidation_accepts_a_frontier_that_moved_past_the_ready_cursor() {
    let cursor = RelayCursor {
        ordinal: 7,
        digest: "a".repeat(64),
    };
    let mut snapshot = checkpoint_barrier_snapshot(&cursor);
    snapshot.operational.checkpoint_ready = Some(cursor.clone());

    // An open ordinary barrier keeps accepting and journalling commands; it
    // only freezes dispatch. The archive still matches the sealed
    // workspace, so a frontier past the ready cursor stays valid.
    snapshot.operational.latest_ordinal = cursor.ordinal + 2;
    snapshot.operational.latest_digest = "b".repeat(64);
    snapshot.materialized.applied_event_ordinal = cursor.ordinal + 2;
    snapshot.materialized.applied_event_digest = "b".repeat(64);
    validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor).unwrap();

    // Losing the barrier, or reaching a different cut, still invalidates it.
    snapshot.operational.checkpoint_ready = Some(RelayCursor {
        ordinal: cursor.ordinal + 1,
        digest: "c".repeat(64),
    });
    assert!(validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor).is_err());
    snapshot.operational.checkpoint_ready = Some(cursor.clone());
    snapshot.operational.checkpoint_barrier = None;
    assert!(validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor).is_err());
}

/// Target-side answer of a successful export.
fn exported_checkpoint_json() -> Vec<u8> {
    serde_json::to_vec(&mj_checkpoint::checkpoint::TargetCheckpoint {
        path: PathBuf::from("/var/lib/hel/workers/session/checkpoint.hel.zip"),
        sha256: "c".repeat(64),
        event_frontier: 7,
        event_frontier_digest: "d".repeat(64),
        timings: None,
        manifest: None,
    })
    .unwrap()
}
fn export_spec_fixture() -> CheckpointExportSpec {
    CheckpointExportSpec {
        consent: Default::default(),
        report_directories: None,
        protocol_version: CHECKPOINT_EXPORT_PROTOCOL_VERSION,
        session: mj_checkpoint::archive::SessionManifest {
            id: LATCH_RELAY_SESSION.into(),
            title: "streamed spec".into(),
            harness_kind: mj_core::config::HarnessKind::Codex,
            profile_id: "codex".into(),
            native_session_id: "native-session".into(),
            created_at: "2026-08-12T00:00:00Z".into(),
            checkpointed_at: "2026-08-16T00:00:00Z".into(),
            hel_version: "test".into(),
            relay_version: "test".into(),
            adapter_version: "acp-v1".into(),
        },
        target: TargetManifest {
            template_id: "podman".into(),
            target_kind: "local-podman".into(),
            details: BTreeMap::new(),
        },
        bundle: BundleManifest {
            id: "project".into(),
            primary_repository: "app".into(),
        },
        relay_root: PathBuf::from("/var/lib/hel/workers/session"),
        harness_home: PathBuf::from("/var/lib/hel/profiles/codex"),
        workspace_root: PathBuf::from("/workspace"),
        repositories: Vec::new(),
        canonical_session: canonical_session_from_materialized(MaterializedSession::empty(
            LATCH_RELAY_SESSION.to_owned(),
        ))
        .unwrap(),
        output_path: PathBuf::from("/var/lib/hel/workers/session/checkpoint.hel.zip"),
    }
}
/// Answers the streamed export with a scripted status, and every other
/// command as a success.
struct ExportExecutor {
    streamed_status: i32,
    streamed_stderr: String,
    retry_stdin_after_failure: bool,
    stdin_calls: Cell<usize>,
    purposes: RefCell<Vec<String>>,
    streamed_spec: RefCell<Vec<u8>>,
}
impl ExportExecutor {
    fn new(streamed_status: i32, streamed_stderr: &str) -> Self {
        Self {
            streamed_status,
            streamed_stderr: streamed_stderr.to_owned(),
            retry_stdin_after_failure: false,
            stdin_calls: Cell::new(0),
            purposes: RefCell::new(Vec::new()),
            streamed_spec: RefCell::new(Vec::new()),
        }
    }
}
impl CommandExecutor for ExportExecutor {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.cancellation_requested()
    }

    fn execute_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute_with_stdin(command, input)
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.purposes.borrow_mut().push(command.purpose.clone());
        Ok(CommandOutput {
            status: 0,
            stdout: exported_checkpoint_json(),
            stderr: Vec::new(),
        })
    }

    fn execute_with_stdin(
        &self,
        command: &CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> Result<CommandOutput> {
        self.purposes.borrow_mut().push(command.purpose.clone());
        let mut spec = Vec::new();
        input.read_to_end(&mut spec)?;
        *self.streamed_spec.borrow_mut() = spec;
        let attempt = self.stdin_calls.get();
        self.stdin_calls.set(attempt + 1);
        let failed = self.streamed_status != 0 && (attempt == 0 || !self.retry_stdin_after_failure);
        Ok(CommandOutput {
            status: if failed { self.streamed_status } else { 0 },
            stdout: if failed {
                Vec::new()
            } else {
                exported_checkpoint_json()
            },
            stderr: if failed {
                self.streamed_stderr.clone().into_bytes()
            } else {
                Vec::new()
            },
        })
    }
}

/// The spec reaches the worker as the same JSON `serde_json::to_vec` gives,
/// although it is serialized while the command reads; a borrowed pack spec
/// matches the owned one. The transcript is far larger than a pipe buffer and
/// the stream's chunks.
#[test]
fn a_streamed_spec_is_the_same_json_as_the_whole_spec() {
    let mut spec = export_spec_fixture();
    spec.canonical_session.transcript = (0..40)
        .map(|index| mj_core::archive::CanonicalTranscriptItem {
            stable_id: format!("item-{index}"),
            position: index,
            latest_content_event_ordinal: None,
            created_at_ms: 0,
            last_changed_at_ms: 0,
            body: mj_core::archive::CanonicalTranscriptBody::System {
                text: format!("{index}: {}", "é\"line\n".repeat(20_000)),
            },
        })
        .collect();
    // serde_json writes an unescaped run in one call; it must cross chunks intact.
    spec.canonical_session
        .transcript
        .push(mj_core::archive::CanonicalTranscriptItem {
            stable_id: "item-unescaped".into(),
            position: 40,
            latest_content_event_ordinal: None,
            created_at_ms: 0,
            last_changed_at_ms: 0,
            body: mj_core::archive::CanonicalTranscriptBody::System {
                text: "a".repeat(1024 * 1024 + 7),
            },
        });
    let expected = serde_json::to_vec(&spec).unwrap();
    assert!(expected.len() > 4 * 1024 * 1024);
    let executor = ExportExecutor::new(0, "");
    send_spec_streamed(
        &executor,
        &CommandSpec::new("stream-spec", Vec::<String>::new()),
        &spec,
        "stream spec",
    )
    .unwrap();
    assert!(executor.streamed_spec.into_inner() == expected);

    let owned = mj_checkpoint::checkpoint::CheckpointPackSpec {
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        relay_root: spec.relay_root.clone(),
        stage_path: PathBuf::from("/stage"),
        canonical_session: spec.canonical_session.clone(),
        output_path: spec.output_path.clone(),
    };
    let stage_path = PathBuf::from("/stage");
    let borrowed = CheckpointPackSpecRef {
        protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
        relay_root: &spec.relay_root,
        stage_path: &stage_path,
        canonical_session: &spec.canonical_session,
        output_path: &spec.output_path,
    };
    let executor = ExportExecutor::new(0, "");
    send_spec_streamed(
        &executor,
        &CommandSpec::new("stream-spec", Vec::<String>::new()),
        &borrowed,
        "stream spec",
    )
    .unwrap();
    assert!(executor.streamed_spec.into_inner() == serde_json::to_vec(&owned).unwrap());
}

/// A session that is working is busy, not wedged. A copy that can run
/// again later leaves at once instead of waiting out the deadline, which
/// would restart the worker and kill the turn in flight.
#[test]
fn a_deferral_attached_as_context_under_more_context_is_still_a_deferral() {
    let deferred = anyhow::anyhow!("relay proxy disconnected during hello")
        .context(CheckpointDeferred::harness_busy())
        .context("connect to the session worker for checkpoint");
    assert!(checkpoint_was_deferred(&deferred), "{deferred:#}");

    let plain = anyhow::anyhow!("relay proxy disconnected during hello")
        .context("connect to the session worker for checkpoint");
    assert!(!checkpoint_was_deferred(&plain), "{plain:#}");
}

#[test]
fn a_close_waits_for_cancellation_before_recovery() {
    let cursor = RelayCursor {
        ordinal: 7,
        digest: "a".repeat(64),
    };
    let mut snapshot = checkpoint_barrier_snapshot(&cursor);
    snapshot.operational.execution = RelayExecutionState::Running;

    assert_eq!(
        BarrierBusyPolicy::of(LatchExclusivity::Interrupt),
        BarrierBusyPolicy::InterruptWhileRunning
    );

    // Stop requests a non-steering cancellation and waits for the real
    // turn boundary instead of selecting restart recovery immediately.
    assert!(
        checkpoint_barrier_wait_ended(
            &snapshot,
            "checkpoint-1",
            BarrierBusyPolicy::InterruptWhileRunning,
            HarnessKind::Codex,
            false,
            false,
        )
        .is_none()
    );
    let interrupted = checkpoint_barrier_wait_ended(
        &snapshot,
        "checkpoint-1",
        BarrierBusyPolicy::InterruptWhileRunning,
        HarnessKind::Codex,
        true,
        true,
    )
    .expect("an unresponsive cancellation ends the wait at the deadline");
    assert!(
        checkpoint_barrier_needs_worker_restart(&interrupted),
        "{interrupted:#}"
    );
    assert!(!checkpoint_was_deferred(&interrupted), "{interrupted:#}");

    // An idle session that never admits the barrier is the real wedge,
    // whatever the policy.
    snapshot.operational.execution = RelayExecutionState::Idle;
    let wedged = checkpoint_barrier_wait_ended(
        &snapshot,
        "checkpoint-1",
        BarrierBusyPolicy::InterruptWhileRunning,
        HarnessKind::Codex,
        true,
        false,
    )
    .expect("the deadline ends the wait");
    assert!(
        checkpoint_barrier_needs_worker_restart(&wedged),
        "{wedged:#}"
    );
    assert!(!checkpoint_was_deferred(&wedged), "{wedged:#}");
}

/// The barrier freezes Mjolnir's dispatch, not the harness. A turn the harness
/// started on its own after the cursor was captured may have written to
/// the workspace while it was staged, so that archive is abandoned.
#[test]
fn a_harness_turn_started_during_capture_abandons_the_archive() {
    let cursor = RelayCursor {
        ordinal: 220,
        digest: "a".repeat(64),
    };
    let mut snapshot = checkpoint_barrier_snapshot(&cursor);
    snapshot.operational.checkpoint_ready = Some(cursor.clone());

    snapshot.operational.last_harness_turn_started_ordinal = Some(cursor.ordinal);
    validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor)
        .expect("a turn that started at or before the cursor is covered by the archive");

    snapshot.operational.last_harness_turn_started_ordinal = Some(cursor.ordinal + 1);
    let error = validate_checkpoint_barrier_snapshot(&snapshot, "checkpoint-1", &cursor)
        .expect_err("a turn that started after the cursor invalidates the capture");
    assert!(checkpoint_was_deferred(&error), "{error:#}");
}

#[test]
fn a_stuck_checkpoint_barrier_is_retried_by_restarting_the_worker() {
    // Both ways the wait can end without a barrier, each wrapped the way
    // the checkpoint path wraps them, and each still asking for the retry.
    let not_admitted =
        CheckpointBarrierUnreachable::not_admitted("checkpoint-976f6746887c5ccd93b9d8bbe120ef06");
    assert_eq!(
        not_admitted.to_string(),
        "ACP relay did not reach checkpoint barrier checkpoint-976f6746887c5ccd93b9d8bbe120ef06"
    );
    for failure in [
        not_admitted,
        CheckpointBarrierUnreachable::runtime_stopped(),
    ] {
        let error = anyhow::Error::new(failure).context("latch a session checkpoint");
        assert!(checkpoint_barrier_needs_worker_restart(&error), "{error:#}");
    }
    assert!(!checkpoint_barrier_needs_worker_restart(&anyhow::anyhow!(
        "export target checkpoint failed with status 1"
    )));
    // The decision reads the type, not the text, so the old wording alone
    // no longer restarts a worker and rewording one cannot stop it either.
    assert!(!checkpoint_barrier_needs_worker_restart(&anyhow::anyhow!(
        "ACP relay did not reach checkpoint barrier checkpoint-1"
    )));
}

#[test]
fn an_incompatible_cancel_turn_requests_worker_recovery() {
    let error = anyhow::Error::new(RelayRejected(mj_core::relay::RelayProtocolError {
        code: mj_core::relay::RelayErrorCode::IncompatibleProtocol,
        message: "request uses protocol 6".into(),
        retryable: false,
        detail: None,
    }))
    .context("cancel active ACP turn before checkpoint barrier");
    assert!(
        checkpoint_cancel_turn_needs_worker_restart(&error),
        "{error:#}"
    );
    assert!(checkpoint_barrier_needs_worker_restart(&error.context(
        CheckpointBarrierUnreachable::cancel_turn_unavailable("checkpoint-1", 6,)
    )));
}
// Hard-won: 0fc100bb4566: a dead worker hello prevented a later Stop from reaching the latch retry
#[test]
fn a_dead_worker_hello_failure_is_retried_by_restarting_the_worker() {
    let dead = anyhow::Error::new(RelayTransportDead::new("the proxy is gone"))
        .context("connect to the session worker for checkpoint");
    assert!(worker_connect_needs_restart(&dead), "{dead:#}");
    assert!(!worker_connect_needs_restart(&anyhow::anyhow!(
        "unknown session"
    )));
}

#[cfg(unix)]
const LATCH_TEST_CHILD: &str = "MJ_TEST_LATCH_CHILD";
#[cfg(unix)]
const CLOSE_CUT_TEST_CHILD: &str = "MJ_TEST_CLOSE_CUT_CHILD";

/// Start a session manager against a live relay and latch a checkpoint on
/// it, exactly as [`Controller::checkpoint_session_latched`] does.
#[cfg(unix)]
async fn latch_a_live_checkpoint(
    relay_root: &Path,
    starts: Option<&Path>,
    release: ReleaseSupport,
    running: bool,
) -> (
    crate::session_manager::SessionManagerChannels,
    ManagedSessionHandle,
    ControllerRelayLease,
    String,
    RelayCursor,
) {
    // The projection refuses events for sessions the controller does not
    // know, so register the one the relay journals for.
    crate::database::save_session(&checkpoint_test_session(LATCH_RELAY_SESSION)).unwrap();
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    channels
        .targets
        .send(vec![latch_relay_target(
            relay_root, starts, release, running,
        )])
        .unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();

    let lease = handle
        .lease_connection(&crate::controller::test_support::session_admission(
            handle.session_id(),
        ))
        .await
        .unwrap();
    let mut relay = ControllerRelayLease::Managed {
        handle: handle.clone(),
        lease: Some(lease),
    };
    let barrier_command_id = new_command_id("checkpoint").unwrap();
    let connection = relay.connection_mut();
    connection
        .submit(
            barrier_command_id.clone(),
            RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: false,
            },
        )
        .await
        .unwrap();
    let barrier = wait_for_checkpoint_barrier(
        connection,
        LATCH_RELAY_SESSION,
        &barrier_command_id,
        CHECKPOINT_BARRIER_TIMEOUT,
        BarrierBusyPolicy::InterruptWhileRunning,
        HarnessKind::Codex,
    )
    .await
    .unwrap();
    assert_eq!(
        barrier.materialized.applied_event_ordinal,
        barrier.operational.latest_ordinal
    );
    let cursor = barrier.operational.checkpoint_ready.clone().unwrap();
    (channels, handle, relay, barrier_command_id, cursor)
}

#[cfg(unix)]
#[tokio::test]
async fn worker_upgrade_defers_a_busy_turn_and_keeps_steering_on_the_same_connection() {
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::worker_upgrade_defers_a_busy_turn_and_keeps_steering_on_the_same_connection",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(LATCH_TEST_CHILD, "1")
            .env("MJ_INSTANCE", "upgrade-in-flight-test")
            .env(LATCH_RELAY_MAX_PROTOCOL, "58")
            .env(LATCH_REJECT_PROJECT_MEMORY, "1")
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let root = tempfile::tempdir().unwrap();
    let starts = root.path().join("starts");
    crate::database::save_session(&checkpoint_test_session(LATCH_RELAY_SESSION)).unwrap();
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    let mut target =
        latch_relay_target(root.path(), Some(&starts), ReleaseSupport::Supported, true);
    target.project_memory = Some(crate::session_manager::ProjectMemorySyncTarget {
        canonical_root: root.path().join("memory"),
        relay: target.spec.clone(),
    });
    channels.targets.send(vec![target]).unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    assert!(
        IdleWorkspaceLease::acquire_for_upgrade(
            &crate::controller::test_support::session_admission(handle.session_id()),
            &handle,
            HarnessKind::Codex
        )
        .await
        .unwrap()
        .is_none()
    );
    handle
        .submit(
            "steering-input".into(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("change direction")],
            },
        )
        .await
        .unwrap();
    handle
        .submit(
            "steer-running".into(),
            RelayCommand::Steer {
                active_prompt_id: "seed-running-prompt".into(),
                queued_prompt_id: "steering-input".into(),
            },
        )
        .await
        .unwrap();
    handle.sync_now().await.unwrap();
    let snapshot = handle.view().snapshot.unwrap();
    assert_eq!(snapshot.operational.relay_protocol_version, Some(58));
    assert!(snapshot.operational.checkpoint_barrier.is_none());
    assert_eq!(
        snapshot.operational.steering.as_ref().unwrap().command_id,
        "steer-running"
    );
    assert_eq!(
        std::fs::read_to_string(&starts).unwrap().lines().count(),
        1,
        "busy deferral must return without detaching or restarting the connection"
    );
    let mut lease = handle
        .lease_connection(&crate::controller::test_support::session_admission(
            handle.session_id(),
        ))
        .await
        .unwrap();
    let connection = lease.connection_mut();
    let barrier_id = new_command_id("checkpoint").unwrap();
    connection
        .submit(
            barrier_id.clone(),
            RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: false,
            },
        )
        .await
        .unwrap();
    let cut = wait_for_checkpoint_barrier(
        connection,
        LATCH_RELAY_SESSION,
        &barrier_id,
        CHECKPOINT_BARRIER_TIMEOUT,
        BarrierBusyPolicy::InterruptWhileRunning,
        HarnessKind::Codex,
    )
    .await
    .unwrap();
    assert!(cut.operational.checkpoint_ready.is_some());
    assert!(
        cut.operational
            .queued_prompts
            .iter()
            .any(|p| p.command_id == "steering-input")
    );
    lease.release();
    channels.shutdown.shutdown().await.unwrap();
}

// Hard-won: 6984aae: live Resume waited for readiness before discarding queued work.
#[cfg(unix)]
#[tokio::test]
async fn live_resume_discards_queue_before_native_readiness() {
    const CHILD: &str = "MJ_RESUME_DISCARD_READY_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            "live_resume_discards_queue_before_native_readiness",
        ))
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join(LATCH_RELAY_SESSION);
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(root.join("resume-discard-before-ready"), b"").unwrap();
    let mut session = checkpoint_test_session(LATCH_RELAY_SESSION);
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: root.clone(),
    }));
    crate::database::save_session(&session).unwrap();
    let controller = Controller {
        config: Default::default(),
        state: mj_core::state::State {
            environment_owners: [(LATCH_RELAY_SESSION.into(), LATCH_RELAY_SESSION.into())]
                .into_iter()
                .collect(),
            sessions: [(LATCH_RELAY_SESSION.into(), session)]
                .into_iter()
                .collect(),
            ..Default::default()
        },
    };
    let target = latch_relay_target(&root, None, ReleaseSupport::Supported, false);
    let backend = targets::TargetLocator::LocalBare {
        worker_root: root.to_string_lossy().into_owned(),
    };
    let owner = crate::controller::test_support::worker_test_permit(
        LATCH_RELAY_SESSION,
        "test discard readiness",
    )
    .unwrap()
    .unwrap();
    let result = owner
        .scope(tokio::time::timeout(
            Duration::from_secs(10),
            controller.observe_started_worker(
                LATCH_RELAY_SESSION,
                &targets::ProcessExecutor,
                super::super::worker_restart::InstalledWorkerRestart {
                    backend: &backend,
                    worker_root: &root.to_string_lossy(),
                    reconnect: &target.spec,
                    launch: None,
                    prepared: true,
                    discard_queued_prompts: Some("discard-before-ready".into()),
                    staged_aws_profile: None,
                    swap_admission: None,
                    messages: &super::super::worker_restart::RESTART_FOR_CHECKPOINT,
                },
            ),
        ))
        .await;
    let connection = result
        .expect("queue discard must unblock native readiness")
        .unwrap();
    drop(connection);
}

#[cfg(unix)]
const WORKER_EXIT_CHILD: &str = "MJ_WORKER_EXIT_DURING_STARTUP_CHILD";

/// Re-run the calling test in an isolated store; true in that child.
#[cfg(unix)]
fn in_isolated_worker_exit_child(name: &str) -> bool {
    if std::env::var_os(WORKER_EXIT_CHILD).is_some() {
        return true;
    }
    let directory = tempfile::tempdir().unwrap();
    IsolatedTest::new(crate::controller::test_support::test_name(
        module_path!(),
        name,
    ))
    .env(WORKER_EXIT_CHILD, "1")
    .isolated_store(directory.path())
    .run();
    false
}

/// Observe a restarted worker that accepts the relay connection, answers
/// readiness once, and then exits while its harness starts, leaving `refusal`
/// as the harness startup failure in `worker-exit.json` under `reason`.
#[cfg(unix)]
async fn observe_worker_that_exits_during_harness_startup(
    reason: &str,
    refusal: &str,
) -> (Controller, anyhow::Error) {
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join(LATCH_RELAY_SESSION);
    std::fs::create_dir_all(&root).unwrap();
    std::fs::write(root.join("resume-discard-before-ready"), b"").unwrap();
    std::fs::write(root.join("exit-while-waiting-for-native"), b"").unwrap();
    std::fs::write(
        root.join(mj_core::relay::WORKER_EXIT_FILE),
        serde_json::json!({
            "reason": reason,
            "harness_startup_failure": {"message": refusal},
        })
        .to_string(),
    )
    .unwrap();
    let mut session = checkpoint_test_session(LATCH_RELAY_SESSION);
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: root.clone(),
    }));
    crate::database::save_session(&session).unwrap();
    let controller = Controller {
        config: Default::default(),
        state: mj_core::state::State {
            environment_owners: [(LATCH_RELAY_SESSION.into(), LATCH_RELAY_SESSION.into())]
                .into_iter()
                .collect(),
            sessions: [(LATCH_RELAY_SESSION.into(), session)]
                .into_iter()
                .collect(),
            ..Default::default()
        },
    };
    let target = latch_relay_target(&root, None, ReleaseSupport::Supported, false);
    let backend = targets::TargetLocator::LocalBare {
        worker_root: root.to_string_lossy().into_owned(),
    };
    let owner = crate::controller::test_support::worker_test_permit(
        LATCH_RELAY_SESSION,
        "test worker exit during harness startup",
    )
    .unwrap()
    .unwrap();
    let result = owner
        .scope(tokio::time::timeout(
            Duration::from_secs(20),
            controller.observe_started_worker(
                LATCH_RELAY_SESSION,
                &targets::ProcessExecutor,
                super::super::worker_restart::InstalledWorkerRestart {
                    backend: &backend,
                    worker_root: &root.to_string_lossy(),
                    reconnect: &target.spec,
                    launch: None,
                    prepared: true,
                    discard_queued_prompts: None,
                    staged_aws_profile: None,
                    swap_admission: None,
                    messages: &super::super::worker_restart::RESTART_FOR_CHECKPOINT,
                },
            ),
        ))
        .await;
    let error = match result.expect("the dead worker must end the readiness wait") {
        Ok(_) => panic!("a worker that exited during startup was observed ready"),
        Err(error) => error,
    };
    (controller, error)
}

#[cfg(unix)]
const NO_NATIVE_HISTORY: &str = "Claude Code has no native history for session 0123456789abcdef0123456789abcdef; the existing conversation cannot be resumed. The session, checkout, and Mjolnir transcript were kept; read the transcript, export any work, and start a fresh session instead of retrying Resume.";

// Hard-won: #1786: a worker that exited during harness startup surfaced as a bare broken pipe.
#[cfg(unix)]
#[tokio::test]
async fn a_restarted_worker_that_dies_during_harness_startup_reports_why() {
    if !in_isolated_worker_exit_child(
        "a_restarted_worker_that_dies_during_harness_startup_reports_why",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (_, error) =
        observe_worker_that_exits_during_harness_startup(NO_NATIVE_HISTORY, NO_NATIVE_HISTORY)
            .await;
    // The transport died after the worker had answered, so it left no worker,
    // and the worker's own refusal leads the chain.
    assert!(
        super::super::worker_restart::WorkerRestartLeftNoWorker::marks(&error),
        "{error:#}"
    );
    let failure = error
        .downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()
        .unwrap_or_else(|| panic!("{error:#}"));
    assert!(
        failure.message.contains("has no native history"),
        "{failure}"
    );
    // The recorded failure leads; the probe's account of the exit follows it.
    assert_eq!(error.to_string(), NO_NATIVE_HISTORY);
    assert!(
        format!("{error:#}").contains("the worker exited: Claude Code has no native history"),
        "{error:#}"
    );
}

// Hard-won: #1786: Resume repair reported a broken pipe, and told the person to retry, instead of the worker's refusal.
#[cfg(unix)]
#[tokio::test]
async fn repair_names_the_missing_native_history_a_dying_worker_recorded() {
    if !in_isolated_worker_exit_child(
        "repair_names_the_missing_native_history_a_dying_worker_recorded",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(NO_NATIVE_HISTORY, NO_NATIVE_HISTORY)
            .await;
    let error = controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    assert!(
        super::super::resume::is_missing_native_history_error(&error),
        "{error:#}"
    );
    let stored = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap();
    assert_eq!(stored.state, SessionState::Error);
    for text in [format!("{error:#}"), stored.last_error.unwrap()] {
        assert!(text.contains("Claude Code has no native history"), "{text}");
        assert!(text.contains("start a fresh session"), "{text}");
        assert!(!text.contains("Broken pipe"), "{text}");
        assert!(!text.contains("Retry Resume when the target"), "{text}");
    }
}

// Hard-won: #1786: Resume repair reported a broken pipe, and told the person to retry, instead of the worker's refusal.
#[cfg(unix)]
#[tokio::test]
async fn repair_names_a_harness_startup_refusal_without_promising_a_retry() {
    if !in_isolated_worker_exit_child(
        "repair_names_a_harness_startup_refusal_without_promising_a_retry",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let refusal = "select required ACP execution mode auto: auto mode unavailable for this model";
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(refusal, refusal).await;
    let error = controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    assert!(
        error.is::<mj_core::relay::WorkerHarnessStartupFailure>(),
        "{error:#}"
    );
    let stored = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap();
    assert_eq!(stored.state, SessionState::Error);
    for text in [format!("{error:#}"), stored.last_error.unwrap()] {
        assert!(text.contains(refusal), "{text}");
        assert!(text.contains("The environment was kept"), "{text}");
        assert!(!text.contains("Broken pipe"), "{text}");
        assert!(!text.contains("Retry Resume when the target"), "{text}");
    }
}

// Hard-won: #1786: the recorded harness failure was replaced by the exit reason, which can say something else.
#[cfg(unix)]
#[tokio::test]
async fn repair_judges_the_recorded_failure_not_the_exit_reason_header() {
    if !in_isolated_worker_exit_child(
        "repair_judges_the_recorded_failure_not_the_exit_reason_header",
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    // A full disk named by the recorded failure keeps the exit retryable even
    // when the exit reason leads with something else.
    let full_disk = "write the harness home: No space left on device (os error 28)";
    let reason = format!("ACP cleanup also failed\n{full_disk}");
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(&reason, full_disk).await;
    controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    let last_error = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap()
        .last_error
        .unwrap();
    assert!(last_error.contains(full_disk), "{last_error}");
    assert!(
        last_error.ends_with("Retry Resume when the target is reachable."),
        "{last_error}"
    );

    // A recorded instruction spread over lines survives whole, on one line,
    // under an exit reason whose header and bridge stderr say otherwise.
    let split = NO_NATIVE_HISTORY.replacen(". The session", ".\nThe session", 1);
    let reason = format!("ACP cleanup also failed: No space left on device\n{split}");
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(&reason, &split).await;
    let error = controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    assert!(
        super::super::resume::is_missing_native_history_error(&error),
        "{error:#}"
    );
    let last_error = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap()
        .last_error
        .unwrap();
    assert_eq!(last_error, NO_NATIVE_HISTORY);
    assert_eq!(format!("{error:#}"), NO_NATIVE_HISTORY);

    // Bridge stderr in `exit.reason` mentioning an earlier missing-history
    // error must not reclassify a different recorded startup failure (either
    // disk exhaustion or another refusal) as missing native history.
    let reason_with_missing_stderr = format!("ACP bridge stderr:\n{NO_NATIVE_HISTORY}");
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(&reason_with_missing_stderr, full_disk)
            .await;
    assert!(
        !super::super::resume::is_missing_native_history_error(&error),
        "stderr must not reclassify a disk-full startup failure: {error:#}"
    );
    controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    let last_error = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap()
        .last_error
        .unwrap();
    assert!(last_error.contains(full_disk), "{last_error}");
    assert!(
        last_error.ends_with("Retry Resume when the target is reachable."),
        "{last_error}"
    );

    let other_refusal = "select required ACP execution mode auto: auto mode unavailable";
    let (mut controller, error) = observe_worker_that_exits_during_harness_startup(
        &reason_with_missing_stderr,
        other_refusal,
    )
    .await;
    assert!(
        !super::super::resume::is_missing_native_history_error(&error),
        "stderr must not reclassify an unrelated startup refusal: {error:#}"
    );
    let error = controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    assert!(
        !super::super::resume::is_missing_native_history_error(&error),
        "{error:#}"
    );
    assert!(
        error.is::<mj_core::relay::WorkerHarnessStartupFailure>(),
        "{error:#}"
    );
    let last_error = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap()
        .last_error
        .unwrap();
    assert!(last_error.contains(other_refusal), "{last_error}");
    assert!(
        !last_error.contains("has no native history"),
        "{last_error}"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn repair_keeps_a_disk_full_harness_startup_exit_retryable() {
    if !in_isolated_worker_exit_child("repair_keeps_a_disk_full_harness_startup_exit_retryable") {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let refusal = "write the harness home: No space left on device (os error 28)";
    let (mut controller, error) =
        observe_worker_that_exits_during_harness_startup(refusal, refusal).await;
    let error = controller
        .settle_repair_failure(LATCH_RELAY_SESSION, error)
        .unwrap();
    let stored = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap();
    let last_error = stored.last_error.unwrap();
    assert!(last_error.contains(refusal), "{last_error}");
    assert!(
        last_error.ends_with("Retry Resume when the target is reachable."),
        "{last_error}"
    );
    assert!(format!("{error:#}").contains(refusal), "{error:#}");
}

#[cfg(unix)]
#[tokio::test]
async fn a_ready_unchanged_worker_settles_an_abandoned_boot_on_the_next_sync() {
    const CHILD: &str = "MJ_QUIET_RESTART_READY_CHILD";
    let name = "a_ready_unchanged_worker_settles_an_abandoned_boot_on_the_next_sync";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(crate::controller::test_support::test_name(
            module_path!(),
            name,
        ))
        .env(CHILD, "1")
        .env(LATCH_CHECKPOINT_ONLY, "1")
        .env("MJ_INSTANCE", "worker-owner-quiet-readiness")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join(LATCH_RELAY_SESSION);
    std::fs::create_dir_all(&root).unwrap();
    drop(mj_worker::relay::DurableRelay::open(&root, LATCH_RELAY_SESSION, "1.0.0").unwrap());
    let durable_target = TargetLocator::LocalBare {
        worker_root: root.clone(),
    };
    let mut session = checkpoint_test_session(LATCH_RELAY_SESSION);
    session.target = Some(Box::new(durable_target.clone()));
    crate::database::save_session(&session).unwrap();
    let mut target = latch_relay_target(&root, None, ReleaseSupport::Supported, false);
    let restarted = root.join("unexpected-restart");
    target.worker_recovery = Some(crate::session_manager::WorkerRecoveryPlan {
        source_target: durable_target.clone(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", ["alive\n"]).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: targets::CommandPlan {
            description: "unexpected restart".into(),
            commands: vec![CommandSpec::new(
                "touch",
                [restarted.to_string_lossy().into_owned()],
            )],
        }
        .into(),
    });
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    channels.targets.send(vec![target]).unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    handle.sync_now().await.unwrap();
    let ordinal = handle.view().snapshot.unwrap().operational.latest_ordinal;
    let admission = channels
        .control
        .session_gate
        .try_start(
            LATCH_RELAY_SESSION,
            crate::recovery_gate::BackgroundWork::WorkerReplacement,
        )
        .unwrap();
    let owner =
        crate::worker_lifecycle::WorkerPermit::acquire(LATCH_RELAY_SESSION, &admission).unwrap();
    drop(admission);
    owner
        .scope_blocking(|| {
            owner.begin_restart(&durable_target, String::new())?;
            crate::database::advance_worker_restart(
                LATCH_RELAY_SESSION,
                owner.operation_id(),
                crate::database::WorkerRestartPhase::Swapping,
            )?;
            crate::database::advance_worker_restart(
                LATCH_RELAY_SESSION,
                owner.operation_id(),
                crate::database::WorkerRestartPhase::AwaitingReadiness,
            )
        })
        .unwrap();
    handle.sync_now().await.unwrap();
    assert!(
        crate::database::load_worker_restart(LATCH_RELAY_SESSION)
            .unwrap()
            .is_some()
    );
    drop(owner);
    handle.sync_now().await.unwrap();
    assert_eq!(
        handle.view().snapshot.unwrap().operational.latest_ordinal,
        ordinal
    );
    assert!(
        crate::database::load_worker_restart(LATCH_RELAY_SESSION)
            .unwrap()
            .is_none()
    );
    assert!(!restarted.exists());
    channels.shutdown.shutdown().await.unwrap();
}

// Hard-won: #1611: Suspend could not reserve a legacy Antigravity worker to upgrade its suspend capability.
#[cfg(unix)]
#[tokio::test]
async fn explicit_suspend_can_reserve_an_idle_legacy_antigravity_worker() {
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let test_name = format!(
            "{}::explicit_suspend_can_reserve_an_idle_legacy_antigravity_worker",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name)
            .env(LATCH_TEST_CHILD, "1")
            .env("MJ_INSTANCE", "legacy-antigravity-suspend-test")
            .env(LATCH_RELAY_MAX_PROTOCOL, "83")
            .isolated_store(directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let root = tempfile::tempdir().unwrap();
    let mut session = checkpoint_test_session(LATCH_RELAY_SESSION);
    session.harness_kind = HarnessKind::Antigravity;
    crate::database::save_session(&session).unwrap();
    let mut relay =
        mj_worker::relay::DurableRelay::open(root.path(), LATCH_RELAY_SESSION, "1.0.0").unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
            native_session_id: "legacy-antigravity".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    // The stand-in's internal idle reservation uses the Codex harness policy.
    relay
        .record_session_update(
            serde_json::from_value(serde_json::json!({
                "sessionUpdate": "session_info_update",
                "_meta": {"execution": {"version": 1, "status": "idle"}}
            }))
            .unwrap(),
        )
        .unwrap();
    drop(relay);
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    channels
        .targets
        .send(vec![latch_relay_target(
            root.path(),
            None,
            ReleaseSupport::Supported,
            false,
        )])
        .unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    wait_until_the_actor_serves_again(&handle).await;
    let admission = crate::controller::test_support::session_admission(handle.session_id());
    assert!(
        IdleWorkspaceLease::acquire_for_upgrade(&admission, &handle, HarnessKind::Antigravity)
            .await
            .unwrap()
            .is_none()
    );
    let mut lease = IdleWorkspaceLease::acquire_for_replacement(
        &admission,
        &handle,
        HarnessKind::Antigravity,
        mj_core::activity::WorkerReplacement::Other,
    )
    .await
    .unwrap()
    .expect("explicit Suspend can reserve the quiet old worker");
    assert!(lease.verify_for_upgrade().await.unwrap());
    lease.release().await.unwrap();
    wait_until_the_actor_serves_again(&handle).await;
    let mut write = IdleWorkspaceLease::acquire(&admission, &handle, HarnessKind::Antigravity)
        .await
        .expect("an idle legacy worker can still admit a workspace write");
    write.verify().await.unwrap();
    write.release().await.unwrap();
    channels.shutdown.shutdown().await.unwrap();
}

// Hard-won: #1498: idle goal upgrades must preserve reviewer admission and reject later native turns.
#[cfg(unix)]
#[tokio::test]
async fn worker_upgrade_reservation_releases_after_abandonment() {
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let test_name = format!(
            "{}::worker_upgrade_reservation_releases_after_abandonment",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        for protocol in [58, 59, 60] {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name.clone())
                .env(LATCH_TEST_CHILD, protocol.to_string())
                .env("MJ_INSTANCE", "upgrade-in-flight-test")
                .env(LATCH_RELAY_MAX_PROTOCOL, protocol.to_string())
                .env(LATCH_REJECT_PROJECT_MEMORY, "1")
                .isolated_store(directory.path())
                .run();
        }
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let root = tempfile::tempdir().unwrap();
    let protocol: u32 = std::env::var(LATCH_TEST_CHILD).unwrap().parse().unwrap();
    std::fs::write(
        root.path().join("upgrade-goal-peer"),
        b"scoped legacy upgrade peer",
    )
    .unwrap();
    crate::database::save_session(&checkpoint_test_session(LATCH_RELAY_SESSION)).unwrap();
    let mut relay =
        mj_worker::relay::DurableRelay::open(root.path(), LATCH_RELAY_SESSION, "1.0.0").unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
            native_session_id: "native-session".into(),
            resumed: true,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay
        .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        })
        .unwrap();
    relay.record_session_update(serde_json::from_value(serde_json::json!({
        "sessionUpdate":"session_info_update", "_meta": {
            "goal":{"objective":"Retain the idle durable goal", "status":"active", "createdAt":42},
            "execution":{"version":1,"status":"idle"}
        }
    })).unwrap()).unwrap();
    let preserved_goal = relay.operational_state().goal;
    drop(relay);
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    let mut target = latch_relay_target(root.path(), None, ReleaseSupport::Supported, false);
    target.project_memory = Some(crate::session_manager::ProjectMemorySyncTarget {
        canonical_root: root.path().join("memory"),
        relay: target.spec.clone(),
    });
    channels.targets.send(vec![target]).unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    wait_until_the_actor_is_safe_to_replace(&handle, HarnessKind::Codex).await;
    // The peer's private reviewer admission is deliberately absent from its
    // public activity snapshot. ReserveIdle must still confirm its absence.
    let reviewer = root.path().join("upgrade-held-reviewer");
    std::fs::write(&reviewer, b"review capture still running").unwrap();
    assert!(
        IdleWorkspaceLease::acquire_for_upgrade(
            &crate::controller::test_support::session_admission(handle.session_id()),
            &handle,
            HarnessKind::Codex
        )
        .await
        .unwrap()
        .is_none()
    );
    assert!(
        reviewer.exists(),
        "deferral must leave admitted review work alive"
    );
    handle.sync_now().await.unwrap();
    assert_eq!(
        handle.view().snapshot.unwrap().operational.goal,
        preserved_goal
    );
    std::fs::remove_file(reviewer).unwrap();
    wait_until_the_actor_is_safe_to_replace(&handle, HarnessKind::Codex).await;
    let mut lease = IdleWorkspaceLease::acquire_for_upgrade(
        &crate::controller::test_support::session_admission(handle.session_id()),
        &handle,
        HarnessKind::Codex,
    )
    .await
    .unwrap()
    .expect("idle worker");
    assert_eq!(lease.protocol_version(), protocol);
    assert!(lease.verify_for_upgrade().await.unwrap());
    assert_eq!(
        lease.lease.connection_mut().operational().goal,
        preserved_goal
    );
    // Native AIR can arrive while the barrier is held. A start and finish
    // after ready invalidates its original cut even though the worker is idle again.
    std::fs::write(root.path().join("upgrade-late-turn"), b"start and finish").unwrap();
    assert!(!lease.verify_for_upgrade().await.unwrap());
    let operational = lease.lease.connection_mut().operational();
    assert!(operational.checkpoint_barrier.is_some());
    assert_eq!(operational.execution, RelayExecutionState::Idle);
    assert!(operational.harness_turn.is_none());
    assert_eq!(operational.goal, preserved_goal);
    drop(lease);
    wait_until_the_actor_is_safe_to_replace(&handle, HarnessKind::Codex).await;
    let mut lease = IdleWorkspaceLease::acquire_for_upgrade(
        &crate::controller::test_support::session_admission(handle.session_id()),
        &handle,
        HarnessKind::Codex,
    )
    .await
    .unwrap()
    .expect("abandoned barrier recovered");
    assert!(lease.verify_for_upgrade().await.unwrap());
    assert_eq!(
        lease.lease.connection_mut().operational().goal,
        preserved_goal
    );
    let first = handle
        .enqueue_submit(
            "first-after-upgrade".into(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("first queued turn")],
            },
        )
        .await
        .unwrap();
    let second = handle
        .enqueue_submit(
            "second-after-upgrade".into(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("second queued turn")],
            },
        )
        .await
        .unwrap();
    lease.release().await.unwrap();
    let first_ordinal = first.wait().await.unwrap();
    let second_ordinal = second.wait().await.unwrap();
    assert!(
        first_ordinal < second_ordinal,
        "queued prompts retain their identity and order"
    );
    handle.sync_now().await.unwrap();
    assert_eq!(
        handle.view().snapshot.unwrap().operational.goal,
        preserved_goal
    );
    let requests = std::fs::read_to_string(root.path().join("upgrade-requests.log")).unwrap();
    assert!(
        requests.lines().any(|name| name == "reserve_idle"),
        "all versions confirm reviewer admission through ReserveIdle"
    );
    assert_eq!(
        requests.lines().any(|name| name == "begin_checkpoint"),
        protocol < mj_core::relay::RELAY_IDLE_GOAL_INTENT_PROTOCOL
    );
    assert!(!requests.lines().any(|name| name == "cancel_turn"));
    if protocol < mj_core::relay::RELAY_IDLE_GOAL_INTENT_PROTOCOL {
        let begin = requests
            .lines()
            .position(|name| name == "begin_checkpoint")
            .unwrap();
        let confirm = requests
            .lines()
            .position(|name| name == "reserve_idle")
            .unwrap();
        assert!(
            begin < confirm,
            "legacy admission establishes the barrier before reviewer confirmation"
        );
    }
    channels.shutdown.shutdown().await.unwrap();
}

/// A close checkpoint cancels an active prompt and waits for the prompt's
/// terminal event before admitting its barrier. The scripted worker clears
/// the prompt only when it receives `CancelTurn`, so a single-start log
/// proves that a responsive cancellation did not take restart recovery.
#[cfg(unix)]
#[tokio::test]
async fn a_close_checkpoint_cancels_a_running_turn_without_restarting_the_worker() {
    // MJ_DATA_DIR is process-global, so keep the database-backed relay
    // actor isolated from unrelated tests.
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::a_close_checkpoint_cancels_a_running_turn_without_restarting_the_worker",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(LATCH_TEST_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let relay_root = tempfile::tempdir().unwrap();
    let start_log_directory = tempfile::tempdir().unwrap();
    let start_log = start_log_directory.path().join("relay-starts");
    let (_channels, _handle, mut relay, _barrier_command_id, _cursor) = latch_a_live_checkpoint(
        relay_root.path(),
        Some(&start_log),
        ReleaseSupport::Supported,
        true,
    )
    .await;
    let snapshot = relay.sync_snapshot().await.unwrap();
    assert_eq!(
        snapshot.operational.execution,
        RelayExecutionState::Idle,
        "the close wait returned before the cancelled turn became idle"
    );
    assert!(
        snapshot.operational.active_prompt.is_none(),
        "the close wait returned before the cancelled prompt settled"
    );
    assert_eq!(
        relay_starts(&start_log),
        1,
        "responsive cancellation restarted worker"
    );
}
/// `wait_for_session` publishes the actor before its first relay sync finishes.
#[cfg(unix)]
async fn wait_until_the_actor_is_safe_to_replace(
    handle: &ManagedSessionHandle,
    harness: HarnessKind,
) {
    for attempt in 0..1000 {
        let served = handle.sync_now().await.is_ok();
        let snapshot = handle.view().snapshot;
        if served
            && snapshot
                .as_ref()
                .is_some_and(|snapshot| snapshot.operational.safe_to_replace(harness))
        {
            return;
        }
        assert!(
            attempt < 999,
            "worker never became safe to replace: {:?}",
            snapshot.map(|snapshot| snapshot.operational.facts())
        );
        tokio::time::sleep(std::time::Duration::from_millis(10)).await;
    }
    unreachable!("the readiness loop returns or panics")
}
/// Ends a held checkpoint barrier the way a close's CompleteCheckpoint
/// decision does, which is what hands ACP dispatch back and moves the floor.
#[cfg(unix)]
async fn complete_held_barrier(relay: &mut ControllerRelayLease, barrier_command_id: &str) {
    relay
        .submit(
            new_command_id("checkpoint-complete").unwrap(),
            RelayCommand::CompleteCheckpoint {
                barrier_command_id: barrier_command_id.to_owned(),
            },
        )
        .await
        .unwrap();
}
/// Ending the latch is the whole point of the split checkpoint: the actor
/// serves the dashboard again while the archive is still being exported,
/// and the events it accepts do not invalidate the latched archive.
#[cfg(unix)]
#[tokio::test]
async fn ending_the_checkpoint_latch_returns_the_connection_to_its_actor() {
    // MJ_DATA_DIR is process-global, so run the database-backed half in an
    // exact child test instead of racing unrelated tests in this process.
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::ending_the_checkpoint_latch_returns_the_connection_to_its_actor",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(LATCH_TEST_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .run();
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();

    // A connection that never comes back would hang the suite instead of
    // failing it, so turn a stall into a hard error.
    std::thread::spawn(|| {
        std::thread::sleep(std::time::Duration::from_secs(120));
        eprintln!("the checkpoint latch never returned its connection");
        std::process::exit(101);
    });

    let relay_root = tempfile::tempdir().unwrap();
    let (_channels, handle, mut relay, barrier_command_id, cursor) =
        latch_a_live_checkpoint(relay_root.path(), None, ReleaseSupport::Supported, false).await;

    // Latch phase: the projection must be read at the exact ready cursor,
    // so the actor cannot reach the relay at all.
    assert!(
        handle.sync_now().await.is_err(),
        "a latched projection must not be advanced by its own actor"
    );

    relay.end_latch();
    wait_until_the_actor_serves_again(&handle).await;

    // Slow phase, before anything else reaches the relay: the controller
    // reads its barrier back through the actor, which must report what the
    // latch already applied.
    let latched = relay.sync_snapshot().await.unwrap();
    validate_checkpoint_barrier_snapshot(&latched, &barrier_command_id, &cursor).unwrap();

    // A prompt accepted while the archive transfers moves the frontier past
    // the ready cursor. The barrier still seals the same workspace.
    let prompt_ordinal = relay
        .submit(
            new_command_id("prompt").unwrap(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
        )
        .await
        .unwrap();
    assert!(prompt_ordinal > cursor.ordinal);
    let snapshot = relay.sync_snapshot().await.unwrap();
    assert!(snapshot.operational.latest_ordinal > cursor.ordinal);
    validate_checkpoint_barrier_snapshot(&snapshot, &barrier_command_id, &cursor).unwrap();

    complete_held_barrier(&mut relay, &barrier_command_id).await;
    handle.sync_now().await.unwrap();
    assert_eq!(
        handle
            .view()
            .snapshot
            .expect("the actor published the completed barrier")
            .operational
            .checkpoint_barrier,
        None
    );
}

#[cfg(unix)]
fn relay_starts(path: &Path) -> usize {
    std::fs::read_to_string(path)
        .unwrap_or_default()
        .lines()
        .count()
}
#[test]
fn checkpoint_persistence_rollback_restores_memory_and_reports_both_failures() {
    let session_id = "0123456789abcdef0123456789abcdef";
    let previous = checkpoint_test_session(session_id);
    let mut changed = previous.clone();
    changed.state = SessionState::Closing;
    changed.last_checkpoint_error = Some("partially installed checkpoint".into());
    let mut state = State::default();
    state.sessions.insert(session_id.into(), changed);

    let error = restore_session_after_persistence_failure(
        &mut state,
        session_id,
        &previous,
        anyhow::anyhow!("verified checkpoint persistence failed"),
        |record| {
            assert_eq!(record, &previous);
            Err(anyhow::anyhow!("rollback database write failed"))
        },
    );

    assert_eq!(state.sessions.get(session_id), Some(&previous));
    let detail = format!("{error:#}");
    assert!(detail.contains("verified checkpoint persistence failed"));
    assert!(detail.contains("rollback database write failed"));
}
#[test]
fn installed_checkpoint_gate_reopens_and_checks_sha() {
    let directory = tempfile::tempdir().unwrap();
    let session_id = "0123456789abcdef0123456789abcdef";
    let checkpoint = write_checkpoint_gate_archive(directory.path(), session_id, 7);
    verify_installed_checkpoint_gate(session_id, &checkpoint).unwrap();

    let mut wrong_sha = checkpoint.clone();
    wrong_sha.sha256 = "b".repeat(64);
    assert!(
        verify_installed_checkpoint_gate(session_id, &wrong_sha)
            .unwrap_err()
            .to_string()
            .contains("SHA changed")
    );
    std::fs::write(
        &checkpoint.archive_path,
        b"changed after first verification",
    )
    .unwrap();
    assert!(
        format!(
            "{:#}",
            verify_installed_checkpoint_gate(session_id, &checkpoint).unwrap_err()
        )
        .contains("installed checkpoint SHA changed")
    );
}
#[cfg(unix)]
#[test]
fn workspace_lease_blocks_prompts_and_releases_without_advancing_recovery() {
    if std::env::var_os(LATCH_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let name = format!(
            "{}::workspace_lease_blocks_prompts_and_releases_without_advancing_recovery",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        let mut command = crate::targets::CommandSpec::new(
            std::env::current_exe().unwrap().to_string_lossy(),
            ["--exact", &name, "--nocapture"],
        );
        command.env.insert(LATCH_TEST_CHILD.into(), "1".into());
        command.env.insert(
            "MJ_DATA_DIR".into(),
            directory.path().to_string_lossy().into(),
        );
        let result =
            crate::targets::CancellableProcessExecutor::with_timeout(Duration::from_secs(60))
                .execute(&command)
                .unwrap();
        assert_eq!(
            result.status,
            0,
            "{}\n{}",
            String::from_utf8_lossy(&result.stdout),
            String::from_utf8_lossy(&result.stderr)
        );
        assert!(
            String::from_utf8_lossy(&result.stdout).contains("1 passed"),
            "child did not run its test"
        );
        return;
    }
    let runtime = mj_core::runtime::daemon_runtime_builder(1).build().unwrap();
    runtime.block_on(async {
        mj_core::runtime::spawn(async {
            let _writer = crate::database::install_isolated_test_writer();
            let root = tempfile::tempdir().unwrap();
            let (_channels, handle, mut relay, barrier, _cursor) =
                latch_a_live_checkpoint(root.path(), None, ReleaseSupport::Supported, false).await;
            relay
                .connection_mut()
                .submit(
                    new_command_id("release-initial").unwrap(),
                    RelayCommand::ReleaseCheckpoint {
                        barrier_command_id: barrier,
                    },
                )
                .await
                .unwrap();
            relay.release();
            wait_until_the_actor_serves_again(&handle).await;
            let before = handle
                .view()
                .snapshot
                .unwrap()
                .operational
                .recovery_floor_ordinal;
            let mut workspace = IdleWorkspaceLease::acquire(
                &crate::controller::test_support::session_admission(handle.session_id()),
                &handle,
                HarnessKind::Codex,
            )
            .await
            .unwrap();
            workspace.verify().await.unwrap();
            drop(workspace);
            wait_until_the_actor_serves_again(&handle).await;
            assert!(
                handle
                    .view()
                    .snapshot
                    .unwrap()
                    .operational
                    .checkpoint_barrier
                    .is_none()
            );
            let mut workspace = IdleWorkspaceLease::acquire(
                &crate::controller::test_support::session_admission(handle.session_id()),
                &handle,
                HarnessKind::Codex,
            )
            .await
            .unwrap();
            let submitting = handle.clone();
            let mut prompt = mj_core::runtime::spawn(async move {
                submitting
                    .submit(
                        new_command_id("after-write").unwrap(),
                        RelayCommand::Prompt {
                            prompt: vec![ContentBlock::Text(TextContent::new("go"))],
                        },
                    )
                    .await
            });
            assert!(
                tokio::time::timeout(Duration::from_millis(50), &mut prompt)
                    .await
                    .is_err(),
                "prompt must wait for the workspace owner"
            );
            workspace.verify().await.unwrap();
            workspace.release().await.unwrap();
            tokio::time::timeout(Duration::from_secs(10), prompt)
                .await
                .unwrap()
                .unwrap()
                .unwrap();
            wait_until_the_actor_serves_again(&handle).await;
            let after = handle.view().snapshot.unwrap();
            assert!(after.operational.checkpoint_barrier.is_none());
            assert_eq!(after.operational.recovery_floor_ordinal, before);
            assert!(
                IdleWorkspaceLease::acquire(
                    &crate::controller::test_support::session_admission(handle.session_id()),
                    &handle,
                    HarnessKind::Codex
                )
                .await
                .is_err(),
                "a queued or running prompt must prevent file injection"
            );
        })
        .await
        .unwrap();
    });
}

#[cfg(unix)]
const IN_PLACE_CLOSE_CHILD: &str = "MJ_TEST_IN_PLACE_CLOSE_CHILD";

/// A cross-target Move pins its mirror generation while retaining the source target without
/// overwriting the session's existing suspend checkpoint or tearing down the
/// source environment before `DestinationOwns` commits.
#[cfg(unix)]
// Hard-won: live Move overflowed the default worker stack during relay sync.
#[test]
fn a_cross_target_move_capture_keeps_the_source_target_and_preserves_session_checkpoint() {
    let runtime = mj_core::runtime::daemon_runtime_builder(1).build().unwrap();
    runtime.block_on(async {
    if std::env::var_os(IN_PLACE_CLOSE_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let name = format!(
            "{}::a_cross_target_move_capture_keeps_the_source_target_and_preserves_session_checkpoint",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(name)
            .env(IN_PLACE_CLOSE_CHILD, "1")
            .env(
                LATCH_RELAY_MAX_PROTOCOL,
                mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
            )
            // Checkpoint-only mode advances lifecycle commands without an ACP harness.
            .env(LATCH_CHECKPOINT_ONLY, "1")
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();

    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let relay_root = data_directory.join("workers").join(LATCH_RELAY_SESSION);
    let profile_home = data_directory.join("profile");
    let archive_directory = data_directory.join("archives");
    for directory in [&relay_root, &profile_home, &archive_directory] {
        std::fs::create_dir_all(directory).unwrap();
    }
    std::fs::create_dir_all(relay_root.join("profile")).unwrap();
    let peer = data_directory.join("sync-peer.py");
    std::fs::write(&peer, r#"import base64, hashlib, json, os, subprocess, sys, threading
exe, root = sys.argv[1:3]
env = os.environ.copy()
env['MJ_TEST_LATCH_RELAY_ROOT'] = root
output_lock = threading.Lock()
child = subprocess.Popen([exe, '--exact', 'stand_in_relay::latch_relay_child_serves_stdio', '--nocapture'], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, text=True, bufsize=1)
def forward():
    for line in child.stdout:
        if line.startswith('{'):
            with output_lock:
                sys.stdout.write(line); sys.stdout.flush()
threading.Thread(target=forward, daemon=True).start()
fields = json.dumps({'ordinal':0,'assessment_state':None,'notification_stack':None,'mailbox':{'mailbox':{},'wake_prompts':{}},'native_use_evidence':None,'pending_prompt_context':None}, separators=(',', ':')).encode()
for line in sys.stdin:
    req = json.loads(line)
    method = req['request']['method']
    params = req['request'].get('params', {})
    if method == 'prepare_sync':
        git = [{'id':r['id'],'capture':{'type':'retained','checkout':r['checkout']}} for r in params['repositories']]
        payload = {'type':'sync_prepared','data':{'prepare_id':'fixture','files':[{'path':'fields.json','sync_type':'whole_file','inode':None,'delta':{'type':'whole','len':len(fields),'sha256':hashlib.sha256(fields).hexdigest()}}],'worker_fields_ordinal':0,'git':git}}
    elif method == 'read_sync_range':
        payload = {'type':'sync_range','data':{'data':base64.b64encode(fields[params['offset']:params['offset']+params['len']]).decode()}}
    elif method == 'release_sync':
        payload = {'type':'sync_released'}
    else:
        child.stdin.write(line); child.stdin.flush(); continue
    with output_lock:
        print(json.dumps({'request_id':req['request_id'],'protocol_version':req['protocol_version'],'result':'ok','payload':payload}),flush=True)
"#).unwrap();
    let executable = std::env::current_exe().unwrap();
    let proxy = format!("python3 -u '{}' '{}' '{}'", peer.display(), executable.display(), relay_root.display());
    mj_core::test_hooks::install_fake_command(
        &relay_root, "hel", &format!("case \"${{2:-}}\" in proxy) {proxy} ;; esac\nexit 0\n"),
    );
    // The existing checkpoint represents the seeded observations; Move must
    // retain it while publishing its new mirror generation.
    let mut seed =
        mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0").unwrap();
    seed.record_observation(mj_core::relay::RelayObservation::SessionOpened {
        native_session_id: "native-session".into(),
        native_continuity_lost: false,
        replaced_unused_native_session_id: None,
        resumed: true,
    })
    .unwrap();
    seed.record_observation(mj_core::relay::RelayObservation::SessionConfigured {
        config_options: Vec::new(),
    })
    .unwrap();
    drop(seed);
    let native_sessions = relay_root.join("profile/sessions/2026/08/14");
    std::fs::create_dir_all(&native_sessions).unwrap();
    std::fs::write(
        native_sessions.join("rollout-native-session.jsonl"),
        b"{\"type\":\"session_meta\",\"payload\":{\"id\":\"native-session\"}}\n",
    )
    .unwrap();
    let mut input = crate::controller::test_support::checkpoint_archive_input(
        LATCH_RELAY_SESSION,
        2,
        Vec::new(),
        Vec::new(),
    );
    current_latch_archive_metadata(&mut input);
    let checkpoint = crate::controller::test_support::write_checkpoint_archive_input(
        &archive_directory,
        LATCH_RELAY_SESSION,
        &input,
    );

    let repository = crate::controller::test_support::committed_repository();
    let mut session = checkpoint_test_session(LATCH_RELAY_SESSION);
    session.target_template_id = "local".into();
    // This stand-in has no connection-owned project-memory transfer endpoint.
    session.no_project_memory = true;
    session.project_directory = Some(repository.path().to_owned());
    session.target = Some(Box::new(TargetLocator::LocalBare {
        worker_root: data_directory.join("workers").join(LATCH_RELAY_SESSION),
    }));
    session.checkpoint = Some(Box::new(checkpoint.clone()));
    crate::database::save_session(&session).unwrap();

    // `validate_move_checkpoint` re-reads the configuration from disk and
    // compares its fingerprint, so the controller's config has to be the
    // persisted one.
    let (config, ()) = Config::update(|config| {
        config.profiles.insert(
            "codex".into(),
            HarnessProfile {
                ..mj_core::config::HarnessProfile::new(
                    mj_core::config::HarnessKind::Codex,
                    profile_home.clone(),
                )
            },
        );
        config
            .targets
            .insert("local".into(), TargetTemplate::LocalBare);
        config.bundles.insert(
            "project".into(),
            ProjectBundle {
                primary_repo: "project".into(),
                repositories: vec![ProjectRepository {
                    id: "project".into(),
                    github: Some("example/project".into()),
                    local: None,
                    destination: "project".into(),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        );
        Ok(())
    })
    .unwrap();

    let mut controller = Controller {
        config,
        state: State {
            environment_owners: [(LATCH_RELAY_SESSION.into(), LATCH_RELAY_SESSION.into())]
                .into_iter()
                .collect(),
            sessions: [(LATCH_RELAY_SESSION.into(), session.clone())]
                .into_iter()
                .collect(),
            ..State::default()
        },
    };

    let selection = mj_core::state::MoveSelection {
        oracle: None,
        oracle_choice: None,
        subagents: None,
        consent: Default::default(),
        skip_keep_paths: Vec::new(),
        clear_resource_allocation: false,
        session_id: LATCH_RELAY_SESSION.into(),
        profile_id: Some("codex".into()),
        target_template_id: Some("local".into()),
        additional_mounts: Some(Vec::new()),
        resource_allocation: None,
    };
    let mut operation = mj_core::state::MoveOperation {
        accepted_origins: Default::default(),
        quota_stop_reason: None,
        quota_completed_command_id: None,
        quota_continuation: None,
        prepared_destination: None,
        accepted_preparation: None,
        acknowledge_interruption: false,
        transfer_route: None,
        consent: Default::default(),
        skip_keep_paths: Vec::new(),
        granted_keys: Vec::new(),
        granted_ec2_rules: Vec::new(),
        in_place_continuation_command_id: None,
        in_place_state: mj_core::state::InPlaceMoveState::Unfenced,
        deferred_environment_changes: Vec::new(),
        source_snapshot: None,
        in_place: false,
        source_checkpoint_only: false,
        operation_id: "move-cross-target-capture".into(),
        selection: selection.clone(),
        source_profile_id: "codex".into(),
        source_target_template_id: "local".into(),
        source_target: session.target.clone().map(|v| *v),
        source_native_session_id: session.native_session_id.clone(),
        inherited_resource_allocation: None,
        inherited_additional_mounts: Vec::new(),
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_target: None,
        destination_native_session_id: None,
        destination_store_id: None,
        configuration_fingerprint: controller
            .move_configuration_fingerprint(&selection)
            .unwrap(),
        checkpoint: None,
        recovery_session: None,
        queue: mj_core::state::ResumeQueueDisposition::Discard,
        phase: mj_core::state::MovePhase::Capturing,
        queue_admission_started: false,
        queue_admission_finished: false,
        cancellation_requested: false,
        created_at: "2026-08-14T12:00:00Z".into(),
        updated_at: "2026-08-14T12:00:00Z".into(),
        error: None,
    };
    crate::database::save_move_operation(&operation).unwrap();

    #[derive(Default)]
    struct RecordingExecutor {
        purposes: std::sync::Mutex<Vec<String>>,
    }
    impl CommandExecutor for RecordingExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.purposes.lock().unwrap().push(command.purpose.clone());
            ProcessExecutor.execute(command)
        }
        fn execute_with_stdin(
            &self,
            command: &CommandSpec,
            mut input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.purposes.lock().unwrap().push(command.purpose.clone());
            anyhow::ensure!(
                command.purpose == "export target checkpoint",
                "unexpected command"
            );
            let checkpoint = mj_worker::checkpoint::export_from_spec_reader(&mut input)?;
            Ok(CommandOutput {
                status: 0,
                stdout: serde_json::to_vec(&checkpoint)?,
                stderr: Vec::new(),
            })
        }
    }

    let channels = crate::session_manager::spawn_session_manager().unwrap();
    channels.control.install_sync_repository_provider(std::sync::Arc::new(|_, repositories| Ok(repositories.unwrap_or_default().into())));
    let mut target = latch_relay_target(&relay_root, None, ReleaseSupport::Supported, false);
    target.spec = CommandSpec::new("python3", ["-u".to_owned(), peer.to_string_lossy().into_owned(), executable.to_string_lossy().into_owned(), relay_root.to_string_lossy().into_owned()]);
    channels.targets.send(vec![target]).unwrap();
    let executor = RecordingExecutor::default();
    let (deferred, controller, operation, channels, executor) =
        mj_core::runtime::spawn(async move {
            let deferred = controller
                .suspend_session_for_move(
                    &crate::controller::test_support::session_admission(LATCH_RELAY_SESSION),
                    LATCH_RELAY_SESSION,
                    &executor,
                    &channels.control,
                    &mut operation,
                    None,
                    crate::controller::lifecycle::SourceTargetDisposition::RetainForInPlaceSwap,
                    crate::controller::move_session::MoveSourceRelay::default(),
                )
                .await
                .unwrap();
            (deferred, controller, operation, channels, executor)
        })
        .await
        .expect("checkpoint task panicked");
    channels.shutdown.shutdown().await.unwrap();

    assert!(
        !deferred,
        "a retained target has no deferred storage cleanup"
    );
    let sealed = &controller.state.sessions[LATCH_RELAY_SESSION];
    assert_eq!(sealed.state, SessionState::Closing);
    assert_eq!(sealed.checkpoint.as_deref(), Some(&checkpoint));
    assert_eq!(sealed.target, session.target);
    assert!(
        operation.checkpoint.is_none(),
        "cross-target Move must not install a daemon checkpoint row"
    );
    assert!(operation.source_snapshot.is_none());
    let published = crate::database::load_published_generation(LATCH_RELAY_SESSION).unwrap().unwrap();
    let pinned = crate::database::load_suspend_generation(LATCH_RELAY_SESSION).unwrap().unwrap();
    assert_eq!(pinned, crate::database::SuspendGeneration::Published { generation: published.generation, history_only: false });
    // The durable record has to agree: recovery reads it, not this process.
    let persisted = crate::database::load_state().unwrap().sessions[LATCH_RELAY_SESSION].clone();
    assert_eq!(persisted.state, SessionState::Closing);
    assert_eq!(persisted.target, session.target);
    assert_eq!(persisted.checkpoint.as_deref(), Some(&checkpoint));

    let purposes = executor.purposes.lock().unwrap().clone();
    for purpose in &purposes {
        let lowered = purpose.to_lowercase();
        assert!(
            !lowered.contains("remove exact")
                && !lowered.contains("delete")
                && !lowered.contains("retire"),
            "cross-target Move capture must not tear down the source before DestinationOwns, but it ran {purpose:?} \
             (all: {purposes:?})"
        );
    }
    assert!(
        !purposes.iter().any(|purpose| purpose.contains("podman")),
        "no container command ran at all: {purposes:?}"
    );
    });
}

/// Run `test_name` in its own process with its own store, behind a scripted
/// worker that makes `late_write` just before it reads the Close. Returns
/// true in that child, where the caller runs its body.
#[cfg(unix)]
fn in_close_cut_child(test_name: &str, late_write: &str) -> bool {
    if std::env::var_os(CLOSE_CUT_TEST_CHILD).is_some() {
        return true;
    }
    let directory = tempfile::tempdir().unwrap();
    let needs_current_worker = matches!(
        test_name,
        "an_automatic_restart_stands_down_instead_of_cancelling_a_running_turn"
            | "a_failed_final_sync_returns_the_session_to_running_and_releases_its_barrier"
            | "restart_session_worker_uses_restart_admission_and_busy_refusal"
            | "suspended_archive_serializes_compact_tool_and_terminal_bodies"
    );
    let needs_worker_binary =
        test_name == "restart_session_worker_uses_restart_admission_and_busy_refusal";
    let test_name = format!(
        "{}::{test_name}",
        module_path!()
            .strip_prefix("mj_controller::")
            .unwrap_or(module_path!())
    );
    let mut test = IsolatedTest::new(test_name)
        .env(CLOSE_CUT_TEST_CHILD, "1")
        .env(LATCH_RELAY_JOURNALS_BEFORE_CLOSE, late_write)
        .env("MJ_DATA_DIR", directory.path());
    if needs_current_worker {
        test = test.env(
            LATCH_RELAY_MAX_PROTOCOL,
            mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
        );
    }
    if needs_worker_binary {
        let worker = directory.path().join("worker-source");
        std::fs::write(&worker, mj_core::worker_build::worker_build_stamp()).unwrap();
        test = test.env("MJ_WORKER_BINARY", worker);
    }
    test.run();
    false
}

#[cfg(unix)]
#[derive(Default)]
struct RestartCheckpointExecutor {
    purposes: std::sync::Mutex<Vec<String>>,
    end_resumable_labels: std::sync::Mutex<Vec<&'static str>>,
    succeed_harness_prepare: bool,
    archive_directory: PathBuf,
}

#[cfg(unix)]
impl RestartCheckpointExecutor {
    fn purposes(&self) -> Vec<String> {
        self.purposes.lock().unwrap().clone()
    }

    fn end_resumable_labels(&self) -> Vec<&'static str> {
        self.end_resumable_labels.lock().unwrap().clone()
    }
}

#[cfg(unix)]
impl CommandExecutor for RestartCheckpointExecutor {
    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        mj_core::targets::DeadlinePause::none()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.cancellation_requested()
    }

    fn execute_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute(command)
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &mj_core::targets::CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> anyhow::Result<mj_core::targets::CommandOutput> {
        self.execute_with_stdin(command, input)
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.purposes.lock().unwrap().push(command.purpose.clone());
        if self.succeed_harness_prepare && command.purpose == "prepare exact managed harness" {
            return Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            });
        }
        targets::ProcessExecutor.execute(command)
    }

    fn end_resumable_work(&self, label: &'static str) -> Result<()> {
        self.end_resumable_labels.lock().unwrap().push(label);
        Ok(())
    }

    fn execute_with_stdin(
        &self,
        command: &CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> Result<CommandOutput> {
        self.purposes.lock().unwrap().push(command.purpose.clone());
        anyhow::ensure!(
            command.purpose == "export target checkpoint",
            "unexpected streamed command {:?}",
            command.purpose
        );
        let spec: CheckpointExportSpec = serde_json::from_reader(input)?;
        let canonical_session = spec.canonical_session.clone();
        let mut archive = crate::controller::test_support::checkpoint_archive_input(
            &spec.session.id,
            canonical_session.event_frontier,
            Vec::new(),
            Vec::new(),
        );
        archive.session = spec.session;
        archive.target = spec.target;
        archive.bundle = spec.bundle;
        archive.canonical_session = canonical_session.clone();
        let metadata = crate::controller::test_support::write_checkpoint_archive_input(
            &self.archive_directory,
            &archive.session.id,
            &archive,
        );
        std::fs::create_dir_all(spec.output_path.parent().context("archive output parent")?)?;
        std::fs::copy(&metadata.archive_path, &spec.output_path)?;
        let checkpoint = mj_checkpoint::checkpoint::TargetCheckpoint {
            path: spec.output_path,
            sha256: metadata.sha256,
            event_frontier: canonical_session.event_frontier,
            event_frontier_digest: canonical_session.event_frontier_digest,
            timings: None,
            manifest: None,
        };
        Ok(CommandOutput {
            status: 0,
            stdout: serde_json::to_vec(&checkpoint)?,
            stderr: Vec::new(),
        })
    }
}

/// The container recreation an upgrade starts on its own may never cancel
/// accepted work. Over a running turn its checkpoint stands down before any
/// barrier is admitted: the turn keeps running (the stand-in worker would
/// clear it on `CancelTurn`), the session stays live, and nothing is
/// recorded as a failure.
#[cfg(unix)]
#[tokio::test]
async fn an_automatic_restart_stands_down_instead_of_cancelling_a_running_turn() {
    if !in_close_cut_child(
        "an_automatic_restart_stands_down_instead_of_cancelling_a_running_turn",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (controller, channels, handle) =
        close_cut_controller_with(SessionState::Running, true).await;
    wait_until_the_actor_serves_again(&handle).await;
    let reservation = IdleWorkspaceLease::acquire_for_replacement(
        &crate::controller::test_support::session_admission(LATCH_RELAY_SESSION),
        &handle,
        controller.state.sessions[LATCH_RELAY_SESSION].harness_kind,
        mj_core::activity::WorkerReplacement::Other,
    )
    .await
    .unwrap();
    assert!(
        reservation.is_none(),
        "a working session must defer replacement"
    );
    handle.sync_now().await.unwrap();
    let snapshot = handle.view().snapshot.expect("live relay view");
    assert_eq!(
        snapshot
            .operational
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some("seed-running-prompt"),
        "the running turn was interrupted"
    );
    assert!(snapshot.operational.checkpoint_barrier.is_none());
    let stored = crate::database::load_session_record(LATCH_RELAY_SESSION)
        .unwrap()
        .unwrap();
    for record in [&controller.state.sessions[LATCH_RELAY_SESSION], &stored] {
        assert_eq!(record.state, SessionState::Running);
        assert_eq!(record.last_error, None);
        assert_eq!(record.last_checkpoint_error, None);
    }
    channels.shutdown.shutdown().await.unwrap();
}

// Hard-won: #1326: an image upgrade stopped accepted work and destroyed its environment.
#[cfg(unix)]
#[tokio::test]
async fn a_queued_container_upgrade_yields_handoff_and_cancels_without_interrupting_work() {
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{Arc, Mutex};
    if !in_close_cut_child(
        "a_queued_container_upgrade_yields_handoff_and_cancels_without_interrupting_work",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, channels, handle) =
        close_cut_controller_with(SessionState::Running, true).await;
    wait_until_the_actor_serves_again(&handle).await;
    let mut plan = targets::container_upgrade_test_plan(LATCH_RELAY_SESSION);
    let name = targets::resource_name(LATCH_RELAY_SESSION).unwrap();
    let record = controller
        .state
        .sessions
        .get_mut(LATCH_RELAY_SESSION)
        .unwrap();
    record.target = Some(Box::new(TargetLocator::LocalPodman {
        container_id: name.clone(),
        workspace_storage: mj_core::state::PodmanWorkspaceLocator::Volume {
            name: format!("{name}-workspace"),
        },
        borrowed_from: None,
    }));
    record.target_runtime = Some(
        (&TargetTemplate::LocalPodman {
            container: serde_json::from_value(serde_json::json!({})).unwrap(),
        })
            .into(),
    );
    crate::database::save_session(record).unwrap();
    let original = record.clone();
    struct BusyEngine {
        cancel: Arc<AtomicBool>,
        admitted: AtomicBool,
        commands: Mutex<Vec<String>>,
        name: String,
    }
    impl CommandExecutor for BusyEngine {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.commands.lock().unwrap().push(command.purpose.clone());
            let stdout = match command.purpose.as_str() {
                "inspect retained session container" => serde_json::to_vec(&serde_json::json!([{
                    "Id": "source-container", "Name": self.name, "Image": "sha256:source", "ImageName": "session-base:2.51.0",
                    "Config": {"Image":"session-base:2.51.0", "Labels": {"dev.mj.managed":"true", "dev.mj.session":LATCH_RELAY_SESSION}},
                    "HostConfig": {}, "Mounts": [], "State": {"Running":true}
                }]))?,
                "probe Mjolnir worker daemon liveness" => b"alive\n".to_vec(),
                _ => anyhow::bail!(
                    "a pending upgrade tried to mutate its busy environment: {}",
                    command.purpose
                ),
            };
            Ok(CommandOutput {
                status: 0,
                stdout,
                stderr: Vec::new(),
            })
        }
        fn cancellation_requested(&self) -> bool {
            self.cancel.load(Ordering::Acquire)
        }
        fn begin_resumable_work(&self) -> Result<()> {
            self.admitted.store(false, Ordering::Release);
            Ok(())
        }
        fn end_resumable_work(&self, _: &'static str) -> Result<()> {
            self.admitted.store(true, Ordering::Release);
            Ok(())
        }
        fn stage_started(&self, stage: ProvisionStage) {
            if stage == ProvisionStage::WaitingForContainerUpgrade {
                assert!(
                    !self.admitted.load(Ordering::Acquire),
                    "waiting for idle held daemon handoff admission"
                );
                self.cancel.store(true, Ordering::Release);
            }
        }
    }
    let cancel = Arc::new(AtomicBool::new(false));
    let intent = crate::database::begin_container_upgrade(
        LATCH_RELAY_SESSION,
        "upgrade-test",
        cancel.clone(),
        plan.clone(),
        None,
    )
    .unwrap();
    let engine = BusyEngine {
        cancel,
        admitted: AtomicBool::new(false),
        commands: Mutex::new(Vec::new()),
        name,
    };
    let error = controller
        .upgrade_container_worker(
            &crate::controller::test_support::session_admission(LATCH_RELAY_SESSION),
            LATCH_RELAY_SESSION,
            &mut plan,
            false,
            &engine,
            &channels.control,
            || panic!("a busy worker cannot commit container replacement"),
        )
        .await
        .unwrap_err();
    assert!(error.to_string().contains("cancelled"), "{error:#}");
    handle.sync_now().await.unwrap();
    let snapshot = handle.view().snapshot.unwrap();
    assert_eq!(
        snapshot
            .operational
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.as_str()),
        Some("seed-running-prompt")
    );
    assert!(snapshot.operational.checkpoint_barrier.is_none());
    assert_eq!(
        crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap(),
        original
    );
    assert_eq!(crate::database::load_session_restarts().unwrap()[0], intent);
    crate::database::request_session_restart_cancel(LATCH_RELAY_SESSION, "upgrade-test").unwrap();
    crate::database::recover_cancelled_session_restart(LATCH_RELAY_SESSION, "upgrade-test")
        .unwrap();
    assert!(crate::database::load_session_restarts().unwrap().is_empty());
    assert_eq!(
        crate::database::load_session_record(LATCH_RELAY_SESSION)
            .unwrap()
            .unwrap(),
        original
    );
    channels.shutdown.shutdown().await.unwrap();
}

/// An unavailable replacement keeps its target, native files and queued mail.
#[cfg(unix)]
#[tokio::test]
async fn restart_retains_an_error_session_when_worker_is_unavailable() {
    if !in_close_cut_child(
        "restart_retains_an_error_session_when_worker_is_unavailable",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, channels, previous_worker) =
        close_cut_controller(SessionState::Error).await;
    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let relay_root = data_directory.join("relay");
    let starts = data_directory.join("checkpoint-only-worker-starts");
    let archive_directory = data_directory.join("fresh-checkpoints");
    std::fs::create_dir_all(&archive_directory).unwrap();
    let record = controller
        .state
        .sessions
        .get_mut(LATCH_RELAY_SESSION)
        .unwrap();
    record.last_error = Some("the previous suspend lost its worker".into());
    record.last_checkpoint_error = Some("worker process is gone".into());
    let target = record.target.clone().expect("retained target");
    let old_checkpoint = record.checkpoint.clone().expect("previous checkpoint");
    let worker_root = match &*target {
        TargetLocator::LocalBare { worker_root } => worker_root.clone(),
        other => panic!("expected the retained local target, got {other:?}"),
    };
    let workspace_marker = worker_root
        .join("workspace")
        .join("untracked-before-restart");
    let temporary_marker = worker_root.join("tmp").join("temporary-before-restart");
    std::fs::create_dir_all(workspace_marker.parent().unwrap()).unwrap();
    std::fs::create_dir_all(temporary_marker.parent().unwrap()).unwrap();
    std::fs::write(&workspace_marker, b"workspace survives").unwrap();
    std::fs::write(&temporary_marker, b"temporary data survives").unwrap();
    crate::database::save_session(record).unwrap();

    // Mail the worker accepted and never handed to the agent; the daemon has
    // marked it accepted and will not send it again (#1616). Submit it through
    // the live worker before retiring it so only one process ever writes to
    // `relay_root` (a retired actor reaps its stand-in relay asynchronously).
    let waiting = mj_core::mailbox::MailboxEvent {
        key: "waiting-message".into(),
        source: "parent".into(),
        wake: false,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "read this with your next prompt".into(),
        },
    };
    let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
    let mut previous_lease = previous_worker.lease_connection(&admission).await.unwrap();
    previous_lease
        .connection_mut()
        .submit(
            "deliver-waiting".into(),
            RelayCommand::DeliverMailboxEvent {
                event: waiting.clone(),
            },
        )
        .await
        .unwrap();
    drop(previous_lease);

    // The session actor disappears before replacement can reserve the worker.
    channels.targets.send_replace(Vec::new());
    tokio::time::timeout(Duration::from_secs(5), async {
        while !previous_worker.is_stopped() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("the dead worker actor did not retire");
    let executor = RestartCheckpointExecutor {
        archive_directory,
        ..Default::default()
    };
    controller
        .restart_session_worker(
            &admission,
            LATCH_RELAY_SESSION,
            &executor,
            &channels.control,
            false,
            || {},
        )
        .await
        .expect_err("an unavailable worker must not be replaced");
    channels.shutdown.shutdown().await.unwrap();

    let sealed = &controller.state.sessions[LATCH_RELAY_SESSION];
    assert_eq!(sealed.state, SessionState::Error);
    assert_eq!(sealed.target, Some(target));
    assert_eq!(sealed.checkpoint.as_deref(), Some(old_checkpoint.as_ref()));
    assert!(
        crate::database::load_session_restart(LATCH_RELAY_SESSION)
            .unwrap()
            .is_none()
    );
    assert_eq!(
        mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
            .unwrap()
            .pending_mailbox_events,
        vec![waiting]
    );
    assert_eq!(
        std::fs::read(workspace_marker).unwrap(),
        b"workspace survives"
    );
    assert_eq!(
        std::fs::read(temporary_marker).unwrap(),
        b"temporary data survives"
    );
    assert!(!starts.exists());

    let purposes = executor.purposes();
    assert!(
        purposes.iter().all(|purpose| {
            let purpose = purpose.to_lowercase();
            !purpose.contains("remove exact")
                && !purpose.contains("remove container")
                && !purpose.contains("temporary volume")
                && !purpose.contains("cleanup stopped target")
        }),
        "failed Restart must retain the target: {purposes:?}"
    );
}

// Hard-won: #1769: `mj restart` refused busy workers with suspend-upgrade wording
// and reused suspend's swap admission label.
#[cfg(unix)]
#[tokio::test]
async fn restart_session_worker_uses_restart_admission_and_busy_refusal() {
    if !in_close_cut_child(
        "restart_session_worker_uses_restart_admission_and_busy_refusal",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (mut controller, channels, handle) =
        close_cut_controller_with(SessionState::Running, false).await;
    wait_until_the_actor_serves_again(&handle).await;
    let data_directory = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let project_directory = data_directory.join("project");
    std::fs::create_dir_all(&project_directory).unwrap();
    let session = controller
        .state
        .sessions
        .get_mut(LATCH_RELAY_SESSION)
        .unwrap();
    session.project_directory = Some(project_directory);
    crate::database::save_session(session).unwrap();
    let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);

    // Keep the stand-in worker non-idle while execution stays idle so the
    // interrupt path reaches the busy refusal without waiting on CancelTurn.
    let mut barrier_lease = handle.lease_connection(&admission).await.unwrap();
    let barrier_id = crate::session_manager::new_command_id("checkpoint").unwrap();
    barrier_lease
        .connection_mut()
        .submit(
            barrier_id.clone(),
            RelayCommand::BeginCheckpoint {
                reason: None,
                preserves_uncertain_steering: false,
            },
        )
        .await
        .unwrap();
    wait_for_checkpoint_barrier(
        barrier_lease.connection_mut(),
        LATCH_RELAY_SESSION,
        &barrier_id,
        CHECKPOINT_BARRIER_TIMEOUT,
        BarrierBusyPolicy::InterruptWhileRunning,
        controller.state.sessions[LATCH_RELAY_SESSION].harness_kind,
    )
    .await
    .unwrap();
    barrier_lease.release();

    let executor = RestartCheckpointExecutor {
        succeed_harness_prepare: true,
        ..Default::default()
    };
    let restart_error = controller
        .restart_session_worker(
            &admission,
            LATCH_RELAY_SESSION,
            &executor,
            &channels.control,
            true,
            || panic!("busy worker must not accept restart"),
        )
        .await
        .expect_err("busy worker must refuse restart");
    let restart_refusal = mj_core::refusal::Refusal::of(&restart_error)
        .unwrap_or_else(|| panic!("busy restart must return a typed refusal: {restart_error:#}"));
    assert_eq!(
        restart_refusal.kind(),
        mj_core::refusal::RefusalKind::Precondition
    );
    assert!(
        restart_refusal
            .message()
            .contains("cannot restart session worker: worker is not idle"),
        "{}",
        restart_refusal.message()
    );
    assert!(
        restart_refusal.message().contains(&format!(
            "mj interrupt-turn --session {LATCH_RELAY_SESSION}"
        )),
        "{}",
        restart_refusal.message()
    );
    assert!(
        restart_refusal
            .message()
            .contains(&format!("mj restart --session {LATCH_RELAY_SESSION}")),
        "{}",
        restart_refusal.message()
    );
    assert!(
        !restart_refusal.message().contains("suspend")
            && !restart_refusal.message().contains("upgrade older worker"),
        "{}",
        restart_refusal.message()
    );
    assert_eq!(
        executor.end_resumable_labels(),
        vec!["prepare worker restart"]
    );

    // Hold the session lease across an interrupt=false restart call so the
    // caller pauses inside idle acquisition while holding the swap admission.
    let held_lease = handle.lease_connection(&admission).await.unwrap();
    let swap_check = controller.restart_session_worker(
        &admission,
        LATCH_RELAY_SESSION,
        &executor,
        &channels.control,
        false,
        || panic!("busy worker must not accept restart"),
    );
    tokio::pin!(swap_check);
    let mut saw_restart_swap = false;
    let deadline = tokio::time::Instant::now() + Duration::from_secs(10);
    while tokio::time::Instant::now() < deadline {
        tokio::select! {
            result = &mut swap_check => {
                panic!("restart returned before the held lease was dropped: {result:?}");
            }
            () = tokio::time::sleep(Duration::from_millis(10)) => {
                let labels = crate::upgrade::active_labels();
                if labels.iter().any(|label| label == "worker swap for restart") {
                    assert!(
                        !labels.iter().any(|label| label == "worker swap for suspend"),
                        "restart must not reuse suspend's swap admission label: {labels:?}"
                    );
                    saw_restart_swap = true;
                    break;
                }
            }
        }
    }
    assert!(
        saw_restart_swap,
        "restart never acquired the restart swap admission label"
    );
    held_lease.release();
    let deferred = swap_check
        .await
        .expect_err("non-interrupt restart over a busy worker must defer");
    assert!(checkpoint_was_deferred(&deferred), "{deferred:#}");

    let suspend_error = crate::worker_lifecycle::run_admitted(
        &admission,
        LATCH_RELAY_SESSION,
        controller.upgrade_session_worker_for_suspend(
            &admission,
            LATCH_RELAY_SESSION,
            &executor,
            &channels.control,
            true,
            || panic!("busy worker must not accept suspend upgrade"),
        ),
    )
    .await
    .expect_err("busy worker must refuse suspend upgrade");
    let suspend_refusal = mj_core::refusal::Refusal::of(&suspend_error).unwrap_or_else(|| {
        panic!("busy suspend upgrade must return a typed refusal: {suspend_error:#}")
    });
    assert!(
        suspend_refusal
            .message()
            .contains("cannot upgrade older worker before suspend: worker is not idle"),
        "{}",
        suspend_refusal.message()
    );
    assert_eq!(
        executor.end_resumable_labels(),
        vec![
            "prepare worker restart",
            "prepare worker restart",
            "prepare worker upgrade for suspend",
        ]
    );
    channels.shutdown.shutdown().await.unwrap();
}

// A failed final sync must give the running session its connection and sync slot back.
#[cfg(unix)]
#[tokio::test]
async fn a_failed_final_sync_returns_the_session_to_running_and_releases_its_barrier() {
    if !in_close_cut_child(
        "a_failed_final_sync_returns_the_session_to_running_and_releases_its_barrier",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let data = PathBuf::from(std::env::var_os("MJ_DATA_DIR").unwrap());
    let repository = crate::controller::test_support::committed_repository();
    let (mut controller, channels, handle) = close_cut_controller(SessionState::Running).await;
    channels
        .control
        .install_sync_repository_provider(std::sync::Arc::new(|_, _| {
            Err(anyhow::anyhow!("injected final sync provider failure"))
        }));
    controller
        .config
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let session = controller
        .state
        .sessions
        .get_mut(LATCH_RELAY_SESSION)
        .unwrap();
    session.target_template_id = "local".into();
    session.project_directory = Some(repository.path().to_owned());
    let TargetLocator::LocalBare { worker_root } = session.target.as_deref().unwrap() else {
        panic!("expected local worker")
    };
    let worker_root = worker_root.clone();
    std::fs::create_dir_all(&worker_root).unwrap();
    crate::database::save_session(session).unwrap();
    let (backend, _) = controller.worker_placement(LATCH_RELAY_SESSION).unwrap();
    let mut launch = controller
        .current_worker_launch_config(LATCH_RELAY_SESSION, &backend)
        .unwrap();
    launch.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
    launch.write(&worker_root.join("launch.json")).unwrap();
    let proxy = latch_relay_proxy_command(&data.join("relay"));
    mj_core::test_hooks::install_fake_worker(
        &worker_root,
        "hel",
        &format!(
            "case \"$1 $2\" in\n'worker liveness') echo alive;;\n'worker stop') exit 0;;\n'worker proxy') if grep -Eq '\"run_mode\"[[:space:]]*:[[:space:]]*\"checkpoint_only\"' '{}/launch.json'; then export MJ_TEST_LATCH_CHECKPOINT_ONLY=1; else unset MJ_TEST_LATCH_CHECKPOINT_ONLY; fi; {proxy};;\n*) exit 1;;\nesac\n",
            worker_root.display()
        ),
    );
    let admission = crate::controller::test_support::session_admission(LATCH_RELAY_SESSION);
    let error = controller
        .suspend_session_managed_controlled(
            &admission,
            LATCH_RELAY_SESSION,
            &ProcessExecutor,
            &channels.control,
            &mj_core::suspend_consent::SuspendConsent::default(),
            None,
            crate::controller::lifecycle::SuspendSettlement::Suspend,
        )
        .await
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("injected final sync provider failure"),
        "{error:#}"
    );
    assert_eq!(
        controller.state.sessions[LATCH_RELAY_SESSION].state,
        SessionState::Running
    );
    assert_eq!(
        crate::database::load_state().unwrap().sessions[LATCH_RELAY_SESSION].state,
        SessionState::Running
    );
    wait_until_the_actor_serves_again(&handle).await;
    let mut lease = handle.lease_connection(&admission).await.unwrap();
    let snapshot = lease.connection_mut().sync().await.unwrap();
    lease.release();
    assert_eq!(snapshot.operational.checkpoint_barrier, None);
    let guard = channels
        .control
        .hold_live_sync(LATCH_RELAY_SESSION)
        .await
        .unwrap();
    drop(guard);
    channels.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
const RELAY_JOB_TEST_CHILD: &str = "MJ_TEST_RELAY_JOB_CHILD";

/// Credential sync used to open a relay connection of its own to every live
/// worker every minute. It now runs as a job on the session actor's own
/// connection: no second connection reaches the worker, and while a
/// lifecycle operation holds the connection the job is deferred rather than
/// connecting around it.
// Hard-won: a6ec3266c340: periodic credential sync opened about nine throwaway remote relay connections per session every five minutes
#[cfg(unix)]
#[tokio::test]
async fn a_relay_job_runs_on_the_actors_own_connection_and_defers_to_a_lease() {
    if std::env::var_os(RELAY_JOB_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        let test_name = format!(
            "{}::a_relay_job_runs_on_the_actors_own_connection_and_defers_to_a_lease",
            module_path!()
                .strip_prefix("mj_controller::")
                .unwrap_or(module_path!())
        );
        IsolatedTest::new(test_name)
            .env(RELAY_JOB_TEST_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();

    struct StatusJob(tokio::sync::oneshot::Sender<Result<()>>);
    impl crate::session_manager::RelayConnectionJob for StatusJob {
        fn run<'a>(
            self: Box<Self>,
            client: &'a mut crate::worker_client::RelayClient,
        ) -> futures::future::BoxFuture<'a, ()> {
            Box::pin(async move {
                let _ = self.0.send(client.status().await.map(|_| ()));
            })
        }
        fn refuse(self: Box<Self>, error: anyhow::Error) {
            let _ = self.0.send(Err(error));
        }
    }
    async fn run_status(handle: &ManagedSessionHandle) -> Result<()> {
        let (reply, response) = tokio::sync::oneshot::channel();
        handle.run_on_connection(Box::new(StatusJob(reply))).await;
        response.await.unwrap()
    }

    let relay_root = tempfile::tempdir().unwrap();
    let start_log = tempfile::tempdir().unwrap();
    let start_log = start_log.path().join("relay-starts");
    crate::database::save_session(&checkpoint_test_session(LATCH_RELAY_SESSION)).unwrap();
    let channels = crate::session_manager::spawn_session_manager().unwrap();
    channels
        .targets
        .send(vec![latch_relay_target(
            relay_root.path(),
            Some(&start_log),
            ReleaseSupport::Supported,
            false,
        )])
        .unwrap();
    let handle = channels
        .control
        .wait_for_session(LATCH_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    wait_until_the_actor_serves_again(&handle).await;
    assert_eq!(relay_starts(&start_log), 1);

    run_status(&handle).await.unwrap();
    assert_eq!(
        relay_starts(&start_log),
        1,
        "the job must use the actor's connection, not open another"
    );

    let lease = handle
        .lease_connection(&crate::controller::test_support::session_admission(
            handle.session_id(),
        ))
        .await
        .unwrap();
    let deferred = run_status(&handle).await.unwrap_err();
    assert!(
        crate::session_manager::RelayJobDeferred::marks(&deferred),
        "{deferred:#}"
    );
    lease.release();
    wait_until_the_actor_serves_again(&handle).await;
    run_status(&handle).await.unwrap();
    assert_eq!(relay_starts(&start_log), 1);
    channels.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn suspended_archive_serializes_compact_tool_and_terminal_bodies() {
    use mj_core::relay::RelayObservation;
    use mj_core::transcript::{TerminalOutputRecord, TranscriptBody};

    if !in_close_cut_child(
        "suspended_archive_serializes_compact_tool_and_terminal_bodies",
        LATE_HARNESS_NOTIFICATION,
    ) {
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let data_dir = mj_core::config::DataLayout::current().root().to_path_buf();
    let relay_root = data_dir.join("relay");
    std::fs::create_dir_all(&relay_root).unwrap();
    let mut relay =
        mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0").unwrap();
    for observation in [
        RelayObservation::SessionOpened {
            native_session_id: "native-session".into(),
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
            resumed: true,
        },
        RelayObservation::SessionConfigured {
            config_options: Vec::new(),
        },
    ] {
        relay.record_observation(observation).unwrap();
    }
    let mut full_body_bytes = 0;
    for turn in 1..=2 {
        relay
            .record_observation(RelayObservation::HarnessTurnStarted {
                started_at_ms: turn,
            })
            .unwrap();
        let output = "tool output\n".repeat(8 * 1024);
        let patch = (0..8192)
            .map(|line| format!("changed line {line:04}\n"))
            .collect::<String>();
        let raw_input = "i".repeat(64 * 1024);
        let tool = serde_json::json!({
            "sessionUpdate": "tool_call", "toolCallId": format!("edit-{turn}"),
            "title": "Edit", "kind": "edit", "status": "completed",
            "content": [
                {"type": "content", "content": {"type": "text", "text": output}},
                {"type": "diff", "path": "notes.txt", "newText": patch},
            ],
            "rawInput": raw_input,
        });
        full_body_bytes += serde_json::to_vec(&tool).unwrap().len();
        relay
            .record_session_update(serde_json::from_value(tool).unwrap())
            .unwrap();
        let terminal_id = format!("unclaimed-{turn}");
        let output = "one\n".repeat(64 * 1024);
        let terminal = TranscriptBody::terminal_output(TerminalOutputRecord {
            terminal_id: terminal_id.clone(),
            output: output.clone().into(),
            truncated: false,
            exit_code: Some(1),
            signal: None,
        });
        full_body_bytes += serde_json::to_vec(&terminal).unwrap().len();
        relay
            .record_observation(RelayObservation::TerminalOutput {
                terminal_id,
                output,
                truncated: false,
                exit_code: Some(1),
                signal: None,
            })
            .unwrap();
        relay
            .record_observation(RelayObservation::HarnessTurnSettled {
                autonomous: None,
                origin: None,
                prompt_in_flight: false,
            })
            .unwrap();
    }
    drop(relay);

    let (controller, channels, handle) = close_cut_controller(SessionState::Closing).await;
    wait_until_the_actor_serves_again(&handle).await;
    let manifest = mj_checkpoint::mirror::Manifest {
        files: crate::controller::test_support::mirror_git_parts(LATCH_RELAY_SESSION, &["project"]),
        repositories_covered: vec!["project".into()],
        primary_repository: None,
        worker_fields_ordinal: 0,
        trigger: "suspend".into(),
        git: mj_core::relay::GitCapture::Captured,
        git_ordinal: None,
        git_ordinals: Default::default(),
        retained_checkouts: Default::default(),
        git_capture_times: None,
        history_only: false,
        git_notices: Vec::new(),
    };
    crate::database::publish_generation(
        LATCH_RELAY_SESSION,
        1,
        0,
        "compact",
        &serde_json::to_string(&manifest).unwrap(),
        false,
    )
    .unwrap();
    crate::database::record_suspend_generation(LATCH_RELAY_SESSION, 1, false).unwrap();
    let record = &controller.state.sessions[LATCH_RELAY_SESSION];
    let mut selected = crate::controller::resume::select_restore_source(
        record,
        &controller.config,
        crate::controller::resume::RestoreScope::FullRestore,
        Some(1),
    )
    .unwrap();
    selected.mirror_fields.as_mut().unwrap().native_use_evidence =
        Some(mj_core::relay::NativeSessionUseEvidence {
            version: 1,
            native_session_id: "barrier-native".into(),
            opened_ordinal: None,
            usage: mj_core::relay::NativeSessionUse::Used,
        });
    let prepared =
        crate::controller::test_support::worker_test_scope_async(LATCH_RELAY_SESSION, async {
            let owner = crate::worker_lifecycle::require(LATCH_RELAY_SESSION).unwrap();
            let (gate, _) = owner.admission().gate_and_session();
            let slot = gate.project_memory_sync_slot(LATCH_RELAY_SESSION);
            let guard = slot.checkpoint().await;
            controller
                .prepare_mirror_archive(record, &selected, false, None, &guard)
                .unwrap()
        })
        .await;
    channels.shutdown.shutdown().await.unwrap();
    let verified = verify_archive_streaming(&prepared.archive.path).unwrap();
    assert_eq!(
        verified.manifest.session.native_session_id,
        "barrier-native"
    );
    let restored = mj_transcript::projection::materialized_session_from_canonical(
        LATCH_RELAY_SESSION,
        &verified.canonical_session,
    )
    .unwrap();
    assert_eq!(
        restored
            .transcript
            .iter()
            .filter(|item| item.body.detail_trimmed())
            .count(),
        4
    );
    let mut archive =
        zip::ZipArchive::new(std::fs::File::open(&prepared.archive.path).unwrap()).unwrap();
    let canonical_bytes = archive.by_name("canonical/session.json").unwrap().size();
    assert!(
        canonical_bytes * 5 < full_body_bytes as u64,
        "{canonical_bytes} of {full_body_bytes}"
    );
    let database = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    let body_bytes: u64 = database.query_row(
        "SELECT sum(length(CAST(body_json AS BLOB))) FROM materialized_transcript_items WHERE session_id = ?1",
        [LATCH_RELAY_SESSION], |row| row.get(0),
    ).unwrap();
    assert!(
        body_bytes * 5 < full_body_bytes as u64,
        "{body_bytes} of {full_body_bytes}"
    );

    let details = data_dir
        .join("tool-details")
        .join(format!("{LATCH_RELAY_SESSION}.mjtd"));
    assert!(details.exists());
    crate::database::delete_session(LATCH_RELAY_SESSION).unwrap();
    assert!(!details.exists());
}
