//! Stand-in relays for the controller and daemon tests.
//!
//! A test that needs a worker relay without a worker starts its test binary
//! again as the relay: the child runs one `--exact` test that calls a function
//! here, which serves the relay protocol on standard input and output from a
//! real relay journal. The test binaries of mj-controller and mj-daemon both
//! define those tests, under the names in `mj_core::test_hooks`, so either
//! can start the relay. The environment each relay reads is defined there.

use std::fs::OpenOptions;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

#[cfg(any(unix, windows))]
use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
use mj_core::config::HarnessKind;
use mj_core::relay::RelayCommand;
#[cfg(any(unix, windows))]
use mj_core::relay::RelayCommandOutcome;

use mj_core::test_hooks::latch_relay::*;
use mj_core::test_hooks::leased_relay::*;

enum LatchFrameOutcome {
    Continue,
    Break,
    ExitAfterFlush,
    StallAndExit,
}

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
struct StandInPeerConfig {
    checkpoint_only: bool,
    max_protocol: Option<u32>,
    startup_delay_ms: u64,
    reject_release: bool,
    #[cfg(any(unix, windows))]
    late_write: Option<String>,
    #[cfg(any(unix, windows))]
    running: bool,
    #[cfg(any(unix, windows))]
    answer_prompts: bool,
    fresh_native: Option<String>,
    replaced_unused: Option<String>,
    quota_barrier_race: bool,
    record_subagent_admission: bool,
    drop_admission_close_reply: bool,
}

impl StandInPeerConfig {
    fn from_env() -> Self {
        Self {
            checkpoint_only: std::env::var_os(LATCH_CHECKPOINT_ONLY).is_some(),
            max_protocol: latch_max_protocol(),
            startup_delay_ms: std::env::var(LATCH_RELAY_STARTUP_DELAY_MS)
                .ok()
                .map(|v| v.parse().unwrap())
                .unwrap_or(0),
            reject_release: std::env::var_os(LATCH_RELAY_REJECT_RELEASE).is_some(),
            #[cfg(any(unix, windows))]
            late_write: std::env::var(LATCH_RELAY_JOURNALS_BEFORE_CLOSE).ok(),
            #[cfg(any(unix, windows))]
            running: std::env::var_os(LATCH_RELAY_RUNNING).is_some(),
            #[cfg(any(unix, windows))]
            answer_prompts: std::env::var_os(LATCH_RELAY_ANSWER_PROMPTS).is_some(),
            fresh_native: std::env::var(LATCH_RELAY_FRESH_NATIVE).ok(),
            replaced_unused: std::env::var(LATCH_RELAY_REPLACED_UNUSED).ok(),
            quota_barrier_race: std::env::var("MJ_TEST_QUOTA_BARRIER_RACE").as_deref() == Ok("1"),
            record_subagent_admission: std::env::var_os(LATCH_RECORD_SUBAGENT_ADMISSION).is_some(),
            drop_admission_close_reply: std::env::var_os(LATCH_DROP_ADMISSION_CLOSE_REPLY)
                .is_some(),
        }
    }
}

struct LatchRelayState {
    root: PathBuf,
    resume_discarded: bool,
    /// Open relay tagged with the `checkpoint_only` mode it was opened in.
    relay: Option<(bool, crate::relay::DurableRelay)>,
    configured: bool,
}

impl Drop for LatchRelayState {
    fn drop(&mut self) {
        if let Some((_, relay)) = self.relay.as_mut() {
            let _ = relay.flush_for_clean_shutdown();
        }
    }
}

impl LatchRelayState {
    fn new(root: PathBuf) -> Self {
        Self {
            root,
            resume_discarded: false,
            relay: None,
            configured: false,
        }
    }

    fn handle_relay_request(
        &mut self,
        request: mj_core::relay::RelayRequestEnvelope,
        cfg: &StandInPeerConfig,
        ready_at: Instant,
        writer: &mut impl std::io::Write,
    ) -> LatchFrameOutcome {
        let root = self.root.clone();
        let checkpoint_only = cfg.checkpoint_only;
        let max_protocol = cfg.max_protocol;
        let reject_release = cfg.reject_release;
        #[cfg(any(unix, windows))]
        let late_write = cfg.late_write.clone();
        #[cfg(any(unix, windows))]
        let journals_before_close = cfg.late_write.is_some();
        #[cfg(any(unix, windows))]
        let running = cfg.running;
        #[cfg(any(unix, windows))]
        let answer_prompts = cfg.answer_prompts;
        if self
            .relay
            .as_ref()
            .is_some_and(|(open_checkpoint_only, _)| *open_checkpoint_only != checkpoint_only)
            && let Some((_, mut relay)) = self.relay.take()
        {
            relay
                .flush_for_clean_shutdown()
                .expect("flush stand-in relay");
            self.configured = false;
        }
        if root.join("upgrade-goal-peer").exists()
            && max_protocol
                .is_some_and(|version| version < mj_core::relay::RELAY_IDLE_GOAL_INTENT_PROTOCOL)
            && let mj_core::relay::RelayRequest::ReserveIdle { command_id } = &request.request
        {
            assert!(
                self.relay.as_ref().is_some_and(|(_, relay)| relay
                    .operational_state()
                    .checkpoint_barrier
                    .as_deref()
                    == Some(command_id.as_str())),
                "old worker's initial ReserveIdle rejects goal intent; only accepted-barrier confirmation is valid"
            );
        }
        let (_, relay) = self.relay.get_or_insert_with(|| {
            let mut relay = if checkpoint_only {
                crate::relay::DurableRelay::open_for_checkpoint(&root, LATCH_RELAY_SESSION, "1.0.0")
            } else {
                crate::relay::DurableRelay::open(&root, LATCH_RELAY_SESSION, "1.0.0")
            }
            .expect("open the test relay journal");
            relay.set_turn_verdict_harness(HarnessKind::Codex);
            if relay.operational_state().native_session_id.is_none() {
                // A launch that names no native session has nothing to load,
                // so the worker opens a new one and has nothing to report.
                let launch_names_native = || {
                    mj_core::worker_launch::WorkerLaunchConfig::read(&root.join("launch.json"))
                        .expect("read the stand-in worker's launch configuration")
                        .native_session_id
                        .is_some()
                };
                let fresh = cfg.fresh_native.clone();
                if let Some(fresh) = fresh.clone().filter(|_| !launch_names_native()) {
                    relay
                        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
                            native_session_id: fresh,
                            native_continuity_lost: false,
                            resumed: false,
                            replaced_unused_native_session_id: None,
                        })
                        .unwrap();
                } else if let Some(fresh) = fresh {
                    let replaced = cfg.replaced_unused.clone();
                    // What a worker restored from a checkpoint journals when the
                    // harness cannot reload the archived native session and this
                    // session never used it.
                    relay
                        .record_observation(mj_core::relay::RelayObservation::SessionRestarted)
                        .unwrap();
                    relay
                        .record_observation(mj_core::relay::RelayObservation::Warning {
                            message: "Claude Code has no native session native-session and this \
                                      session never used it; continuing in a new empty session"
                                .into(),
                        })
                        .unwrap();
                    relay
                        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
                            native_session_id: fresh,
                            native_continuity_lost: false,
                            resumed: false,
                            replaced_unused_native_session_id: replaced,
                        })
                        .unwrap();
                } else {
                    relay
                        .record_observation(mj_core::relay::RelayObservation::SessionOpened {
                            native_session_id: "native-session".into(),
                            native_continuity_lost: false,
                            resumed: true,
                            replaced_unused_native_session_id: None,
                        })
                        .unwrap();
                }
            }
            if !relay.operational_state().goal.synchronized() && !checkpoint_only {
                relay
                    .record_session_update(
                        serde_json::from_value(serde_json::json!({
                            "sessionUpdate":"session_info_update",
                            "_meta":{"goal":null,"execution":{"version":1,"status":"idle"}}
                        }))
                        .unwrap(),
                    )
                    .unwrap();
            }
            #[cfg(any(unix, windows))]
            if running
                && relay.operational_state().active_prompt.is_none()
                && !root.join("cancellation-accepted").exists()
            {
                let response = relay.handle(mj_core::relay::RelayRequestEnvelope {
                    request_id: "seed-running-request".into(),
                    protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                    request: mj_core::relay::RelayRequest::Submit {
                        command_id: "seed-running-prompt".into(),
                        command: RelayCommand::Prompt {
                            prompt: vec![ContentBlock::Text(TextContent::new("running"))],
                        },
                    },
                });
                assert!(matches!(
                    response.body,
                    mj_core::relay::RelayResponseBody::Ok {
                        payload: mj_core::relay::RelayResponsePayload::Accepted { .. }
                    }
                ));
                let claimed = relay
                    .claim_pending_commands(true)
                    .expect("seed the running prompt");
                assert_eq!(claimed.len(), 1);
                assert_eq!(claimed[0].command_id, "seed-running-prompt");
            }
            (checkpoint_only, relay)
        });
        if matches!(&request.request, mj_core::relay::RelayRequest::Submit { command_id, command: RelayCommand::ClearQueuedPrompts } if command_id == "discard-before-ready")
        {
            self.resume_discarded = true;
        }
        let discard_ready =
            !root.join("resume-discard-before-ready").exists() || self.resume_discarded;
        if !checkpoint_only && !self.configured && Instant::now() >= ready_at && discard_ready {
            relay
                .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
                    config_options: Vec::new(),
                })
                .unwrap();
            self.configured = true;
        }
        if root.join("test-native-not-ready").exists() {
            relay.set_acp_ready(false);
        }
        if matches!(
            &request.request,
            mj_core::relay::RelayRequest::Submit {
                command: RelayCommand::BeginCheckpoint { .. },
                ..
            }
        ) {
            assert!(
                checkpoint_only || relay.operational_state().native_session_is_ready(),
                "checkpoint submitted before current ACP startup finished"
            );
        }
        if cfg.quota_barrier_race {
            if matches!(
                &request.request,
                mj_core::relay::RelayRequest::Submit {
                    command: RelayCommand::BeginCheckpoint { .. },
                    ..
                } | mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch { .. }
            ) {
                relay
                    .record_observation(mj_core::relay::RelayObservation::HarnessTurnStarted {
                        started_at_ms: mj_core::clock::epoch_millis(),
                    })
                    .unwrap();
            }
            assert!(
                !matches!(
                    &request.request,
                    mj_core::relay::RelayRequest::Submit {
                        command: RelayCommand::CancelTurn,
                        ..
                    }
                ),
                "automatic quota Move cancelled new work"
            );
        }
        let late_turn = Path::new(&root).join("upgrade-late-turn");
        if late_turn.exists()
            && matches!(
                request.request,
                mj_core::relay::RelayRequest::Status | mj_core::relay::RelayRequest::Attach { .. }
            )
        {
            std::fs::remove_file(late_turn).unwrap();
            relay
                .record_observation(mj_core::relay::RelayObservation::HarnessTurnStarted {
                    started_at_ms: mj_core::clock::epoch_millis(),
                })
                .unwrap();
            relay
                .record_observation(mj_core::relay::RelayObservation::HarnessTurnSettled {
                    autonomous: None,
                    origin: Some("test autonomous completion".into()),
                    prompt_in_flight: false,
                })
                .unwrap();
        }
        // The harness keeps talking while a checkpoint barrier holds: this
        // lands one write of its own after the daemon's last look and before
        // its Close, through the same relay calls the worker runtime uses.
        #[cfg(any(unix, windows))]
        if matches!(
            &request.request,
            mj_core::relay::RelayRequest::Submit {
                command: RelayCommand::Close { .. },
                ..
            }
        ) {
            match late_write.as_deref() {
                Some(LATE_HARNESS_NOTIFICATION) => {
                    relay
                        .record_session_update(
                            serde_json::from_value(serde_json::json!({
                                "sessionUpdate": "session_info_update",
                                "title": "A title the harness chose after the turn"
                            }))
                            .unwrap(),
                        )
                        .expect("record a harness notification");
                }
                Some(LATE_HARNESS_QUESTION) => {
                    relay
                        .record_observation(
                            mj_core::relay::RelayObservation::ElicitationRequested {
                                request: mj_core::elicitation::ElicitationRequest {
                                    id: "late-question".into(),
                                    message: "May I continue?".into(),
                                    title: None,
                                    description: None,
                                    fields: Vec::new(),
                                    tool_permission: None,
                                },
                            },
                        )
                        .expect("record a harness question");
                }
                Some(other) => panic!("unknown late write {other:?}"),
                None => {}
            }
        }
        if cfg.record_subagent_admission
            && let mj_core::relay::RelayRequest::SetSubagentAdmission { open } = &request.request
        {
            record_test_subagent_admission(Path::new(&root), *open);
            let marker = Path::new(&root).join("drop-admission-close-reply-once");
            if !open && cfg.drop_admission_close_reply && !marker.exists() {
                std::fs::write(marker, b"dropped").expect("record the dropped close reply");
                return LatchFrameOutcome::Break;
            }
        }
        let response = if Path::new(&root).join("upgrade-held-reviewer").exists()
            && matches!(
                request.request,
                mj_core::relay::RelayRequest::ReserveIdle { .. }
            ) {
            mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id,
                protocol_version: request.protocol_version,
                body: mj_core::relay::RelayResponseBody::Ok {
                    payload: mj_core::relay::RelayResponsePayload::IdleReservation {
                        ordinal: None,
                    },
                },
            }
        } else if reject_release && requests_checkpoint_release(&request) {
            unparseable_request_response(&request)
        } else if matches!(
            request.request,
            mj_core::relay::RelayRequest::SetOperatorAway { .. }
        ) {
            mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id.clone(),
                protocol_version: request.protocol_version,
                body: mj_core::relay::RelayResponseBody::Ok {
                    payload: mj_core::relay::RelayResponsePayload::Status(
                        relay.operational_state(),
                    ),
                },
            }
        } else if matches!(
            &request.request,
            mj_core::relay::RelayRequest::ReadRetiredLogins { .. }
                | mj_core::relay::RelayRequest::AckRetiredLogin { .. }
        ) {
            let worker_root = std::fs::read_to_string(Path::new(&root).join("staged-worker-root"))
                .map(PathBuf::from)
                .unwrap_or_else(|_| PathBuf::from(&root));
            let payload = match &request.request {
                mj_core::relay::RelayRequest::ReadRetiredLogins { after } => {
                    let deferred = relay.in_place_move_hold_active()
                        || crate::worker_runtime::reload_commit::retired_logins_deferred(
                            &worker_root,
                        )
                        .unwrap();
                    let (logins, has_more) = if deferred {
                        (Vec::new(), false)
                    } else {
                        crate::worker_runtime::reload_commit::read_retired_logins_page(
                            &worker_root,
                            after.as_deref(),
                            mj_core::credentials::RETIRED_LOGIN_PAGE_RAW_BYTES,
                        )
                        .unwrap()
                    };
                    mj_core::relay::RelayResponsePayload::RetiredLogins {
                        logins,
                        has_more,
                        deferred,
                    }
                }
                mj_core::relay::RelayRequest::AckRetiredLogin { id, fingerprint } => {
                    crate::worker_runtime::reload_commit::ack_retired_login(
                        &worker_root,
                        id,
                        fingerprint,
                    )
                    .unwrap();
                    mj_core::relay::RelayResponsePayload::RetiredLoginAcknowledged
                }
                _ => unreachable!(),
            };
            mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id.clone(),
                protocol_version: request.protocol_version,
                body: mj_core::relay::RelayResponseBody::Ok { payload },
            }
        } else if matches!(
            &request.request,
            mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch { .. }
        ) && (Path::new(&root).join("lose-in-place-hold-reply").exists()
            || Path::new(&root).join("internal-in-place-hold").exists()
            || Path::new(&root).join("reject-in-place-hold").exists())
        {
            // Fault injection for the dispatch-hold reply. `reject` refuses
            // before committing; the other two commit the hold in the worker
            // journal and then either lose the reply with the transport or
            // report `Internal` after the commit, as a failed snapshot
            // persist does.
            let protocol_version = max_protocol
                .map(|limit| limit.min(mj_core::relay::RELAY_PROTOCOL_VERSION))
                .unwrap_or(request.protocol_version);
            let reject = Path::new(&root).join("reject-in-place-hold");
            if reject.exists() {
                std::fs::remove_file(&reject).unwrap();
                mj_core::relay::RelayResponseEnvelope {
                    request_id: request.request_id,
                    protocol_version,
                    body: mj_core::relay::RelayResponseBody::Error {
                        error: mj_core::relay::relay_protocol_error(
                            mj_core::relay::RelayErrorCode::InvalidState,
                            "dispatch is already held by another operation",
                            false,
                            None,
                        ),
                    },
                }
            } else {
                let mut response = relay.handle(request);
                assert!(
                    matches!(response.body, mj_core::relay::RelayResponseBody::Ok { .. }),
                    "the fault injection must commit the hold first: {response:?}"
                );
                let lost = Path::new(&root).join("lose-in-place-hold-reply");
                if lost.exists() {
                    std::fs::remove_file(&lost).unwrap();
                    return LatchFrameOutcome::ExitAfterFlush;
                }
                std::fs::remove_file(Path::new(&root).join("internal-in-place-hold")).unwrap();
                response.body = mj_core::relay::RelayResponseBody::Error {
                    error: mj_core::relay::relay_protocol_error(
                        mj_core::relay::RelayErrorCode::Internal,
                        "persist relay snapshot failed after commit",
                        true,
                        None,
                    ),
                };
                response
            }
        } else if let mj_core::relay::RelayRequest::RestartHarnessInPlace {
            candidate_id,
            operation_id,
            expected_store_id,
            launch_config,
        } = &request.request
        {
            let body = if Path::new(&root).join("reject-in-place-restart").exists() {
                mj_core::relay::relay_error(
                    mj_core::relay::RelayErrorCode::InvalidState,
                    "cannot restart harness in place while a turn or effectful command is in progress",
                    true,
                    None,
                )
            } else {
                match relay.admit_in_place_harness_restart(operation_id, expected_store_id) {
                    Err(error) => mj_core::relay::RelayResponseBody::Error { error: *error },
                    Ok(crate::relay::InPlaceHarnessRestartDecision::AlreadyRestarted) => {
                        mj_core::relay::RelayResponseBody::Ok {
                            payload: mj_core::relay::RelayResponsePayload::HarnessRestartedInPlace,
                        }
                    }
                    Ok(crate::relay::InPlaceHarnessRestartDecision::Proceed) => {
                        let worker_root =
                            std::fs::read_to_string(Path::new(&root).join("staged-worker-root"))
                                .map(PathBuf::from)
                                .unwrap_or_else(|_| PathBuf::from(&root));
                        let promoted = (|| -> anyhow::Result<()> {
                            if let Some(candidate_id) = candidate_id {
                                use crate::worker_runtime::reload_commit::*;
                                validate_candidate(
                                    &worker_root,
                                    candidate_id,
                                    operation_id,
                                    expected_store_id,
                                )?;
                                let pending = mj_core::worker_launch::PendingInPlaceReload {
                                    operation_id: operation_id.clone(),
                                    expected_store_id: expected_store_id.clone(),
                                    candidate_id: candidate_id.clone(),
                                    git_setup_name: None,
                                };
                                commit_pending_reload(&worker_root, &pending)?;
                                relay.mark_in_place_harness_committed(
                                    operation_id,
                                    expected_store_id,
                                )?;
                                apply_committed_reload(&worker_root, &pending)?;
                                // Mirror the worker's post-bridge GC: the
                                // apply retires the candidate, and cleanup is
                                // a separate worker-owned pass.
                                crate::worker_runtime::reload_commit::sweep_retired_candidate(
                                    &worker_root,
                                    candidate_id,
                                );
                            } else {
                                launch_config.write(&worker_root.join("launch.json"))?;
                            }
                            Ok(())
                        })();
                        if let Err(error) = promoted {
                            panic!("stand-in candidate promotion failed: {error:#}");
                        }
                        if Path::new(&root).join("fail-in-place-after-commit").exists() {
                            let message = "replacement harness failed after commit".to_owned();
                            relay
                                .mark_in_place_harness_failed_after_commit(
                                    operation_id,
                                    expected_store_id,
                                    message.clone(),
                                )
                                .unwrap();
                            std::fs::write(worker_root.join(mj_core::relay::WORKER_EXIT_FILE), serde_json::to_vec(&serde_json::json!({ "reason": message, "harness_startup_failure": { "message": message } })).unwrap()).unwrap();
                            mj_core::relay::RelayResponseBody::Error {
                                error: mj_core::relay::relay_protocol_error(
                                    mj_core::relay::RelayErrorCode::Internal,
                                    message,
                                    false,
                                    Some(
                                        mj_core::relay::RelayErrorDetail::ReloadFailedAfterCommit {
                                            operation_id: operation_id.clone(),
                                        },
                                    ),
                                ),
                            }
                        } else {
                            match relay
                                .mark_in_place_harness_restarted(operation_id, expected_store_id)
                            {
                                Ok(()) => {
                                    let lost = Path::new(&root).join("lose-in-place-restart-reply");
                                    if lost.exists() {
                                        std::fs::remove_file(lost).unwrap();
                                        return LatchFrameOutcome::ExitAfterFlush;
                                    }
                                    // The reply is still coming when the controller leaves.
                                    let stalled =
                                        Path::new(&root).join("stall-in-place-restart-reply");
                                    if stalled.exists() {
                                        std::fs::remove_file(stalled).unwrap();
                                        return LatchFrameOutcome::StallAndExit;
                                    }
                                    mj_core::relay::RelayResponseBody::Ok { payload: mj_core::relay::RelayResponsePayload::HarnessRestartedInPlace }
                                }
                                Err(error) => mj_core::relay::relay_error(
                                    mj_core::relay::RelayErrorCode::Internal,
                                    format!("complete in-place harness restart: {error:#}"),
                                    false,
                                    None,
                                ),
                            }
                        }
                    }
                }
            };
            mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id.clone(),
                protocol_version: max_protocol
                    .map(|limit| limit.min(mj_core::relay::RELAY_PROTOCOL_VERSION))
                    .unwrap_or(request.protocol_version),
                body,
            }
        } else if let Some(response) = subagent_connection_response(&request) {
            response
        } else {
            let mut request = request;
            if max_protocol.is_some() {
                // Run the current durable relay's behavior while speaking
                // the older version negotiated by this test worker.
                request.protocol_version = mj_core::relay::RELAY_PROTOCOL_VERSION;
            }
            let mut response = relay.handle(request);
            if let Some(max_protocol) = max_protocol {
                response.protocol_version =
                    max_protocol.min(mj_core::relay::RELAY_PROTOCOL_VERSION);
            }
            response
        };
        let disconnected = mj_core::relay::write_relay_frame(writer, &response).is_err();
        let buffered_turn = root.join("idle-suspend-buffered-turn");
        if buffered_turn.exists()
            && matches!(
                response.body,
                mj_core::relay::RelayResponseBody::Ok {
                    payload: mj_core::relay::RelayResponsePayload::SuspendReservation {
                        ordinal: Some(_),
                        ..
                    }
                }
            )
        {
            std::fs::remove_file(buffered_turn).unwrap();
            relay
                .record_observation(mj_core::relay::RelayObservation::HarnessTurnStarted {
                    started_at_ms: mj_core::clock::epoch_millis(),
                })
                .unwrap();
        }
        if checkpoint_only {
            relay.dispatch_checkpoint_only().unwrap();
        }
        for claimed in relay
            .claim_pending_commands(true)
            .expect("claim relay commands")
        {
            match claimed.command {
                RelayCommand::BeginCheckpoint { .. } => {
                    relay
                        .record_checkpoint_ready(&claimed.command_id)
                        .expect("report the checkpoint barrier ready");
                }
                #[cfg(any(unix, windows))]
                RelayCommand::Prompt { .. } if answer_prompts => {
                    relay
                        .record_session_update(
                            serde_json::from_value(serde_json::json!({
                                "sessionUpdate": "agent_message_chunk",
                                "content": {"type": "text", "text": LATCH_RELAY_ANSWER}
                            }))
                            .unwrap(),
                        )
                        .expect("answer the prompt");
                    relay
                        .record_command_completed(
                            &claimed.command_id,
                            RelayCommandOutcome::Prompt {
                                work_facts: None,
                                diagnostic: None,
                                stop_reason: "end_turn".into(),
                                usage: None,
                            },
                        )
                        .expect("complete the answered prompt");
                }
                #[cfg(any(unix, windows))]
                RelayCommand::Close { .. } if journals_before_close => {
                    relay
                        .record_command_completed(&claimed.command_id, RelayCommandOutcome::Closed)
                        .expect("close the relay");
                }
                #[cfg(any(unix, windows))]
                RelayCommand::CancelTurn => {
                    let prompt_id = relay
                        .operational_state()
                        .active_prompt
                        .as_ref()
                        .map(|prompt| prompt.command_id.clone())
                        .expect("a prompt to cancel");
                    relay
                        .record_command_completed(
                            &claimed.command_id,
                            RelayCommandOutcome::Cancelled,
                        )
                        .expect("complete the cancellation");
                    if Path::new(&root).join("unsettled-cancellation").exists() {
                        std::fs::write(Path::new(&root).join("cancellation-accepted"), b"accepted")
                            .unwrap();
                        continue;
                    }
                    if let Some(steering) = relay
                        .operational_state()
                        .steering
                        .filter(|s| s.status == mj_core::relay::SteeringStatus::Pending)
                    {
                        relay
                            .record_command_completed(
                                &steering.command_id,
                                RelayCommandOutcome::SteeringReturned {
                                    queued_command_id: steering.queued_prompt_id,
                                },
                            )
                            .expect("return the pending steer");
                    }
                    relay
                        .record_command_completed(
                            &prompt_id,
                            RelayCommandOutcome::Prompt {
                                work_facts: None,
                                diagnostic: None,
                                stop_reason: "cancelled".into(),
                                usage: None,
                            },
                        )
                        .expect("complete the cancelled prompt");
                }
                _ => {}
            }
        }
        if disconnected {
            LatchFrameOutcome::Break
        } else {
            LatchFrameOutcome::Continue
        }
    }
}

fn latch_max_protocol() -> Option<u32> {
    std::env::var(LATCH_RELAY_MAX_PROTOCOL)
        .ok()
        .and_then(|value| value.parse::<u32>().ok())
        .or(Some(mj_core::relay::RELAY_CHANGE_WAIT_PROTOCOL))
}

fn handle_pre_relay_request(
    root: &Path,
    request: &mj_core::relay::RelayRequestEnvelope,
    max_protocol: Option<u32>,
    writer: &mut impl std::io::Write,
) -> bool {
    if std::env::var_os(LATCH_REJECT_PROJECT_MEMORY).is_some() {
        assert!(
            !request.request.method_name().contains("project_memory"),
            "idle worker upgrade must not require a project-memory transfer"
        );
    }
    if root.join("upgrade-goal-peer").exists() {
        use std::io::Write as _;
        let name = match &request.request {
            mj_core::relay::RelayRequest::Submit {
                command: RelayCommand::BeginCheckpoint { .. },
                ..
            } => "begin_checkpoint",
            mj_core::relay::RelayRequest::Submit {
                command: RelayCommand::CancelTurn,
                ..
            } => "cancel_turn",
            _ => request.request.method_name(),
        };
        let mut log = OpenOptions::new()
            .create(true)
            .append(true)
            .open(root.join("upgrade-requests.log"))
            .unwrap();
        writeln!(log, "{name}").unwrap();
    }
    if std::env::var_os("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS").is_some()
        && matches!(
            &request.request,
            mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch { .. }
                | mj_core::relay::RelayRequest::RestartHarnessInPlace { .. }
                | mj_core::relay::RelayRequest::DiscardHeldMoveCommands { .. }
                | mj_core::relay::RelayRequest::SubmitFront { .. }
                | mj_core::relay::RelayRequest::ReleaseInPlaceMoveDispatch { .. }
                | mj_core::relay::RelayRequest::Submit {
                    command: mj_core::relay::RelayCommand::InstallPromptContext { .. },
                    ..
                }
        )
    {
        use std::io::Write as _;
        let mut log = OpenOptions::new()
            .create(true)
            .append(true)
            .open(root.join("in-place-move-requests.log"))
            .unwrap();
        let name = match &request.request {
            mj_core::relay::RelayRequest::Submit {
                command: mj_core::relay::RelayCommand::InstallPromptContext { .. },
                ..
            } => "install_prompt_context",
            other => other.method_name(),
        };
        writeln!(log, "{name}").unwrap();
    }
    // A worker that dies while its harness starts: it has accepted the
    // connection and answered readiness, and then goes away.
    if matches!(
        request.request,
        mj_core::relay::RelayRequest::WaitForChange { .. }
    ) && root.join("exit-while-waiting-for-native").exists()
    {
        std::process::exit(1);
    }
    let payload = match &request.request {
        mj_core::relay::RelayRequest::Hello { supported, .. } => {
            let negotiated = max_protocol
                .unwrap_or(mj_core::relay::RELAY_PROTOCOL_VERSION)
                .min(supported.max);
            Some(mj_core::relay::RelayResponsePayload::Hello {
                negotiated,
                relay_version: if max_protocol.is_some() {
                    "older-protocol-test"
                } else {
                    "1.0.0"
                }
                .into(),
                session_id: LATCH_RELAY_SESSION.into(),
                worker_build: None,
            })
        }
        mj_core::relay::RelayRequest::PollSubagentQueue { .. }
        | mj_core::relay::RelayRequest::WaitForChange { .. }
        | mj_core::relay::RelayRequest::SubagentRequests => subagent_connection_response(request)
            .map(|response| match response.body {
                mj_core::relay::RelayResponseBody::Ok { payload } => payload,
                _ => unreachable!(),
            }),
        _ => None,
    };
    if let Some(payload) = payload {
        let protocol_version = match &payload {
            mj_core::relay::RelayResponsePayload::Hello { negotiated, .. } => *negotiated,
            _ => request.protocol_version,
        };
        mj_core::relay::write_relay_frame(
            writer,
            &mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id.clone(),
                protocol_version,
                body: mj_core::relay::RelayResponseBody::Ok { payload },
            },
        )
        .expect("answer a queue or hello request");
        return true;
    }
    // Connection-only requests must not open another journal owner while
    // the control connection holds the relay.
    if let Some(refusal) = connection_only_refusal(request) {
        mj_core::relay::write_relay_frame(writer, &refusal)
            .expect("answer a connection-only request");
        return true;
    }
    false
}

#[cfg(any(unix, windows))]
const STAND_IN_RELAY_LOCK: &str = "s.lock";
#[cfg(any(unix, windows))]
const STAND_IN_LATCH_DAEMON_ENV: &str = "MJ_STAND_IN_LATCH_DAEMON";

/// Keep the stand-in socket path well under macOS's 104-byte `sun_path` limit
/// regardless of how deep the test fixture root is.
#[cfg(any(unix, windows))]
fn stand_in_relay_sock_path(root: &Path) -> PathBuf {
    use sha2::{Digest as _, Sha256};
    let canonical = root.canonicalize().unwrap_or_else(|_| root.to_path_buf());
    let digest = Sha256::digest(canonical.to_string_lossy().as_bytes());
    let mut hex = String::with_capacity(16);
    for byte in &digest[..8] {
        use std::fmt::Write as _;
        let _ = write!(&mut hex, "{byte:02x}");
    }
    std::env::temp_dir().join(format!("mjl-{hex}.sock"))
}

#[cfg(any(unix, windows))]
struct BlockingLocalRead {
    inner: mj_core::local_sockets::LocalReadHalf,
    runtime: tokio::runtime::Handle,
}
#[cfg(any(unix, windows))]
impl std::io::Read for BlockingLocalRead {
    fn read(&mut self, buf: &mut [u8]) -> std::io::Result<usize> {
        use tokio::io::AsyncReadExt;
        self.runtime.block_on(self.inner.read(buf))
    }
}
#[cfg(any(unix, windows))]
struct BlockingLocalWrite {
    inner: mj_core::local_sockets::LocalWriteHalf,
    runtime: tokio::runtime::Handle,
}
#[cfg(any(unix, windows))]
impl std::io::Write for BlockingLocalWrite {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        use tokio::io::AsyncWriteExt;
        self.runtime.block_on(self.inner.write(buf))
    }
    fn flush(&mut self) -> std::io::Result<()> {
        use tokio::io::AsyncWriteExt;
        self.runtime.block_on(self.inner.flush())
    }
}
#[cfg(any(unix, windows))]
fn stand_in_runtime() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_multi_thread()
        // Test relay only drives sockets; avoid one thread per host CPU.
        .worker_threads(2)
        .enable_all()
        .build()
        .expect("stand-in socket runtime")
}

/// Relay server half of the checkpoint latch test.
///
/// A durable relay only reports a checkpoint barrier ready once a dispatch
/// driver claims it, so this also runs the one step the worker runtime
/// performs for a barrier. It does nothing unless a parent test points it
/// at a relay journal root.
pub fn serve_latch_relay() {
    let Some(root) = std::env::var_os(LATCH_RELAY_ROOT) else {
        return;
    };
    let root = PathBuf::from(root);
    #[cfg(any(unix, windows))]
    if std::env::var_os(STAND_IN_LATCH_DAEMON_ENV).is_some() {
        run_latch_relay_daemon(root);
        return;
    }
    // With `--nocapture` libtest writes `test <name> ... ` without a
    // trailing newline before the body runs. End that line first so it
    // cannot glue itself onto the first protocol frame.
    println!();
    let mut reader = std::io::stdin().lock();
    let mut writer = std::io::stdout().lock();

    #[cfg(any(unix, windows))]
    serve_latch_relay_unix(root, &mut reader, &mut writer);
}

fn record_latch_relay_start() {
    if let Some(starts) = std::env::var_os(LATCH_RELAY_STARTS) {
        use std::io::Write;
        let mut log = OpenOptions::new()
            .create(true)
            .append(true)
            .open(starts)
            .expect("open the relay start log");
        writeln!(log, "{}", std::process::id()).expect("record this relay start");
    }
}

#[cfg(any(unix, windows))]
fn run_latch_relay_daemon(root: PathBuf) {
    use std::io::{BufRead, BufReader, Write};
    use std::sync::{Arc, Condvar, Mutex};
    let runtime = stand_in_runtime();
    let handle = runtime.handle().clone();

    struct DaemonPeers {
        active: usize,
        seen_any: bool,
        shutting_down: bool,
    }
    struct PeerGuard {
        peers: Arc<(Mutex<DaemonPeers>, Condvar)>,
    }
    impl Drop for PeerGuard {
        fn drop(&mut self) {
            let (guard, cv) = &*self.peers;
            let mut status = guard.lock().unwrap_or_else(|e| e.into_inner());
            status.active -= 1;
            if status.active == 0 {
                cv.notify_all();
            }
        }
    }

    let lock_path = root.join(STAND_IN_RELAY_LOCK);
    let sock_path = stand_in_relay_sock_path(&root);
    let lock = OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(&lock_path)
        .expect("open stand-in relay daemon lock");
    match lock.try_lock() {
        Ok(()) => {}
        Err(std::fs::TryLockError::WouldBlock) => {
            if handle
                .block_on(mj_core::local_sockets::connect_local_stream(&sock_path))
                .is_ok()
            {
                return;
            }
            lock.lock()
                .expect("wait for retiring stand-in relay daemon");
            if handle
                .block_on(mj_core::local_sockets::connect_local_stream(&sock_path))
                .is_ok()
            {
                return;
            }
        }
        Err(std::fs::TryLockError::Error(error)) => {
            panic!("acquire stand-in relay daemon lock: {error}");
        }
    }
    let _ = std::fs::remove_file(&sock_path);
    let (listener, socket) = {
        let _enter = runtime.enter();
        mj_core::local_sockets::bind_owned_local_listener(&sock_path)
            .expect("bind stand-in relay socket")
    };
    let state = Arc::new(Mutex::new(LatchRelayState::new(root)));
    let peers = Arc::new((
        Mutex::new(DaemonPeers {
            active: 0,
            seen_any: false,
            shutting_down: false,
        }),
        Condvar::new(),
    ));
    let accept_state = Arc::clone(&state);
    let accept_peers = Arc::clone(&peers);
    std::thread::spawn(move || {
        loop {
            let Ok(pending) = handle.block_on(listener.accept_pending()) else {
                break;
            };
            let state = Arc::clone(&accept_state);
            let peers = Arc::clone(&accept_peers);
            {
                let (guard, _) = &*peers;
                let mut status = guard.lock().unwrap_or_else(|e| e.into_inner());
                if status.shutting_down {
                    drop(pending);
                    break;
                }
                status.active += 1;
            }
            let peer_runtime = handle.clone();
            std::thread::spawn(move || {
                let peer_guard = PeerGuard { peers };
                let Ok(stream) = peer_runtime.block_on(pending.finish()) else {
                    return;
                };
                let (read, write) = stream.into_split();
                // serde_json::to_writer emits small writes; buffering avoids hundreds of thousands
                // of block_on socket writes for a large frame.
                let mut peer_writer = std::io::BufWriter::new(BlockingLocalWrite {
                    inner: write,
                    runtime: peer_runtime.clone(),
                });
                let mut peer_reader = BufReader::new(BlockingLocalRead {
                    inner: read,
                    runtime: peer_runtime,
                });
                let mut line = String::new();
                if peer_reader
                    .read_line(&mut line)
                    .ok()
                    .filter(|n| *n > 0)
                    .is_none()
                {
                    return;
                }
                let Ok(peer_cfg) = serde_json::from_str::<StandInPeerConfig>(&line) else {
                    return;
                };
                {
                    let (guard, _) = &*peer_guard.peers;
                    let mut status = guard.lock().unwrap_or_else(|e| e.into_inner());
                    if status.shutting_down {
                        return;
                    }
                    status.seen_any = true;
                }
                let ready_at = Instant::now() + Duration::from_millis(peer_cfg.startup_delay_ms);
                if peer_writer
                    .write_all(b"OK\n")
                    .and_then(|()| peer_writer.flush())
                    .is_err()
                {
                    return;
                }
                let mut race_barrier = None;
                while let Ok(Some(peer_req)) = mj_core::relay::read_relay_frame(&mut peer_reader) {
                    if let mj_core::relay::RelayRequest::ReserveSuspendIdle { command_id } =
                        &peer_req.request
                        && state
                            .lock()
                            .unwrap_or_else(|e| e.into_inner())
                            .root
                            .join("idle-suspend-buffered-turn")
                            .exists()
                    {
                        race_barrier = Some(command_id.clone());
                    }
                    let outcome = state
                        .lock()
                        .unwrap_or_else(|e| e.into_inner())
                        .handle_relay_request(peer_req, &peer_cfg, ready_at, &mut peer_writer);
                    match outcome {
                        LatchFrameOutcome::Continue => {}
                        LatchFrameOutcome::Break => break,
                        LatchFrameOutcome::ExitAfterFlush => {
                            if let Some((_, relay)) = state
                                .lock()
                                .unwrap_or_else(|e| e.into_inner())
                                .relay
                                .as_mut()
                            {
                                let _ = relay.flush_for_clean_shutdown();
                            }
                            break;
                        }
                        LatchFrameOutcome::StallAndExit => {
                            if let Some((_, relay)) = state
                                .lock()
                                .unwrap_or_else(|e| e.into_inner())
                                .relay
                                .as_mut()
                            {
                                let _ = relay.flush_for_clean_shutdown();
                            }
                            std::thread::sleep(Duration::from_secs(3));
                            break;
                        }
                    }
                }
                if let Some(command_id) = race_barrier
                    && let Some((_, relay)) = state
                        .lock()
                        .unwrap_or_else(|e| e.into_inner())
                        .relay
                        .as_mut()
                {
                    relay
                        .cancel_checkpoint_barrier_on_disconnect(&command_id)
                        .unwrap();
                }
            });
        }
    });

    let (guard, cv) = &*peers;
    let started = Instant::now();
    let mut status = guard.lock().unwrap_or_else(|e| e.into_inner());
    loop {
        if status.active == 0 && (status.seen_any || started.elapsed() >= Duration::from_secs(10)) {
            status.shutting_down = true;
            drop(socket);
            break;
        }
        let (next, _) = cv
            .wait_timeout(status, Duration::from_millis(100))
            .unwrap_or_else(|e| e.into_inner());
        status = next;
    }
    drop(status);
    if let Some((_, mut relay)) = state.lock().unwrap_or_else(|e| e.into_inner()).relay.take() {
        let _ = relay.flush_for_clean_shutdown();
    }
    drop(lock);
    std::process::exit(0);
}

#[cfg(any(unix, windows))]
fn connect_latch_relay_daemon(
    root: &Path,
    config: &StandInPeerConfig,
    runtime: &tokio::runtime::Runtime,
) -> (
    std::io::BufReader<BlockingLocalRead>,
    std::io::BufWriter<BlockingLocalWrite>,
) {
    use std::io::{BufRead, BufReader, Write};
    use std::process::{Command, Stdio};
    let handle = runtime.handle().clone();

    let sock_path = stand_in_relay_sock_path(root);
    let mut spawned = false;
    let deadline = Instant::now() + Duration::from_secs(15);
    loop {
        if let Ok(stream) =
            handle.block_on(mj_core::local_sockets::connect_local_stream(&sock_path))
        {
            let (read, write) = stream.into_split();
            let mut peer_writer = std::io::BufWriter::new(BlockingLocalWrite {
                inner: write,
                runtime: handle.clone(),
            });
            let mut peer_reader = BufReader::new(BlockingLocalRead {
                inner: read,
                runtime: handle.clone(),
            });
            let mut line = String::new();
            if serde_json::to_writer(&mut peer_writer, config).is_ok()
                && peer_writer.write_all(b"\n").is_ok()
                && peer_writer.flush().is_ok()
                && peer_reader.read_line(&mut line).is_ok()
                && line.trim_end() == "OK"
            {
                return (peer_reader, peer_writer);
            }
            spawned = false;
        }
        if !spawned {
            spawned = true;
            let exe = std::env::current_exe().expect("resolve stand-in test binary");
            let args: Vec<_> = std::env::args_os().skip(1).collect();
            let mut command = Command::new(exe);
            command
                .args(args)
                .env(STAND_IN_LATCH_DAEMON_ENV, "1")
                .stdin(Stdio::null())
                .stdout(Stdio::null())
                .stderr(Stdio::inherit());
            #[cfg(unix)]
            {
                use std::os::unix::process::CommandExt;
                command.process_group(0);
            }
            let mut child = command.spawn().expect("spawn stand-in relay daemon");
            std::thread::spawn(move || {
                let _ = child.wait();
            });
        }
        assert!(
            Instant::now() < deadline,
            "stand-in relay daemon at {} did not accept connections",
            sock_path.display()
        );
        std::thread::sleep(Duration::from_millis(5));
    }
}

#[cfg(any(unix, windows))]
fn serve_latch_relay_unix(
    root: PathBuf,
    reader: &mut impl std::io::BufRead,
    writer: &mut impl std::io::Write,
) {
    use std::io::{BufRead as _, BufReader, Write as _};
    let runtime = stand_in_runtime();
    let mut proxy: Option<(
        BufReader<BlockingLocalRead>,
        std::io::BufWriter<BlockingLocalWrite>,
    )> = None;
    let config = StandInPeerConfig::from_env();
    while let Some(request) =
        mj_core::relay::read_relay_frame(reader).expect("read a relay request")
    {
        let max_protocol = latch_max_protocol();
        if cut_quiescence_test_hook(&request, writer) || move_recovery_test_hook(&request, writer) {
            continue;
        }
        if handle_pre_relay_request(&root, &request, max_protocol, writer) {
            continue;
        }
        // Wait on any test command hold outside the shared relay daemon so
        // concurrent proxy connections do not stall behind a held command.
        hold_named_relay_command(&request.request);

        let (proxy_reader, proxy_writer) = proxy.get_or_insert_with(|| {
            record_latch_relay_start();
            connect_latch_relay_daemon(&root, &config, &runtime)
        });
        if serde_json::to_writer(&mut *proxy_writer, &request).is_err()
            || proxy_writer.write_all(b"\n").is_err()
            || proxy_writer.flush().is_err()
        {
            break;
        }
        let mut line = String::new();
        match proxy_reader.read_line(&mut line) {
            Ok(0) | Err(_) => break,
            Ok(_) => {
                writer
                    .write_all(line.as_bytes())
                    .expect("write forwarded stand-in relay response");
                writer
                    .flush()
                    .expect("flush forwarded stand-in relay response");
            }
        }
    }
}

#[cfg(all(test, any(unix, windows)))]
mod tests {
    use super::{BlockingLocalRead, BlockingLocalWrite, stand_in_runtime};
    use std::io::{BufRead, BufReader, BufWriter, Write};

    #[test]
    fn buffered_local_socket_round_trips_large_json_frame() {
        let runtime = stand_in_runtime();
        let dir = tempfile::tempdir().unwrap();
        let socket = dir.path().join("frame.sock");
        let (listener, _guard) = {
            let _entered = runtime.enter();
            mj_core::local_sockets::bind_owned_local_listener(&socket).unwrap()
        };

        let server = std::thread::spawn(move || {
            let runtime = stand_in_runtime();
            let pending = runtime.block_on(listener.accept_pending()).unwrap();
            let (read, write) = runtime.block_on(pending.finish()).unwrap().into_split();
            let mut reader = BufReader::new(BlockingLocalRead {
                inner: read,
                runtime: runtime.handle().clone(),
            });
            let mut writer = BufWriter::new(BlockingLocalWrite {
                inner: write,
                runtime: runtime.handle().clone(),
            });
            let mut frame = String::new();
            reader.read_line(&mut frame).unwrap();
            let value: serde_json::Value = serde_json::from_str(&frame).unwrap();
            serde_json::to_writer(&mut writer, &value).unwrap();
            writer.write_all(b"\n").unwrap();
            writer.flush().unwrap();
            value
        });

        let (read, write) = runtime
            .block_on(mj_core::local_sockets::connect_local_stream(&socket))
            .unwrap()
            .into_split();
        let mut reader = BufReader::new(BlockingLocalRead {
            inner: read,
            runtime: runtime.handle().clone(),
        });
        let mut writer = BufWriter::new(BlockingLocalWrite {
            inner: write,
            runtime: runtime.handle().clone(),
        });
        let expected = serde_json::json!({"body": "line\n".repeat(32 * 1024)});
        assert!(serde_json::to_vec(&expected).unwrap().len() > 64 * 1024);
        serde_json::to_writer(&mut writer, &expected).unwrap();
        writer.write_all(b"\n").unwrap();
        writer.flush().unwrap();
        let mut frame = String::new();
        reader.read_line(&mut frame).unwrap();
        let actual: serde_json::Value = serde_json::from_str(&frame).unwrap();
        assert_eq!(actual, expected);
        assert_eq!(server.join().unwrap(), expected);
    }
}

// Emulate a stop published by a decision serialized just before barrier release.
#[cfg(any(unix, windows))]
fn move_recovery_test_hook(
    request: &mj_core::relay::RelayRequestEnvelope,
    writer: &mut impl std::io::Write,
) -> bool {
    let Some(root) = std::env::var_os("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT").map(PathBuf::from) else {
        return false;
    };
    let mode = std::env::var("MJ_TEST_MOVE_RECOVERY_MODE").unwrap();
    if mode == "legacy_disconnect" && root.join("test-arm-disconnect").exists() {
        std::process::exit(0);
    }
    let disconnect = mode == "late_disconnect"
        && root.join("test-arm-disconnect").exists()
        && matches!(request.request, mj_core::relay::RelayRequest::Status);
    if !requests_checkpoint_release(request) && !disconnect {
        return false;
    }
    if mode == "stays_open" {
        let mj_core::relay::RelayRequest::Submit { command_id, .. } = &request.request else {
            unreachable!()
        };
        let response = mj_core::relay::RelayResponseEnvelope {
            request_id: request.request_id.clone(),
            protocol_version: request.protocol_version,
            body: mj_core::relay::RelayResponseBody::Ok {
                payload: mj_core::relay::RelayResponsePayload::Accepted {
                    command_id: command_id.clone(),
                    ordinal: 0,
                },
            },
        };
        serde_json::to_writer(&mut *writer, &response).unwrap();
        writeln!(writer).unwrap();
        writer.flush().unwrap();
        return true;
    }
    if mode == "late_request" || mode == "late_reject" || mode == "late_disconnect" {
        let operation = mj_core::worker_suspend::read::<mj_core::worker_suspend::AcceptedSuspend>(
            &root,
            mj_core::worker_suspend::ACCEPTED,
        )
        .unwrap()
        .unwrap()
        .operation()
        .to_owned();
        let request = mj_core::worker_suspend::SuspendRequest {
            operation,
            worker: if mode == "late_disconnect" {
                mj_core::worker_suspend::read(&root, "test-draining-worker.json")
                    .unwrap()
                    .unwrap()
            } else {
                mj_core::worker_suspend::WorkerIdentity {
                    pid: 999_999_999,
                    start: 1,
                }
            },
            checkout: root
                .join("origin")
                .join(".mj/clones")
                .join(LATCH_RELAY_SESSION),
            child_sessions: vec![],
        };
        mj_core::worker_suspend::write(&root, mj_core::worker_suspend::REQUEST, &request).unwrap();
        if mode == "late_disconnect" {
            std::process::exit(0);
        }
    }
    if mode == "reject" || mode == "late_reject" {
        let response = mj_core::relay::RelayResponseEnvelope {
            request_id: request.request_id.clone(),
            protocol_version: request.protocol_version,
            body: mj_core::relay::relay_error(
                mj_core::relay::RelayErrorCode::InvalidState,
                "injected release refusal",
                false,
                None,
            ),
        };
        serde_json::to_writer(&mut *writer, &response).unwrap();
        writeln!(writer).unwrap();
        writer.flush().unwrap();
        return true;
    }
    false
}

// Test-only proxy fault points: a held RPC or a held reconnect after a refusal.
#[cfg(any(unix, windows))]
fn cut_quiescence_test_hook(
    request: &mj_core::relay::RelayRequestEnvelope,
    writer: &mut impl std::io::Write,
) -> bool {
    use mj_core::relay::{RelayErrorCode, RelayRequest};
    let Some(path) = std::env::var_os("MJ_TEST_CUT_QUIESCE_HOOK").map(PathBuf::from) else {
        return false;
    };
    let mode = std::env::var("MJ_TEST_CUT_QUIESCE_MODE").unwrap();
    if matches!(request.request, RelayRequest::RequestQuiesce { .. }) {
        std::fs::write(path.with_extension("requested"), b"requested").unwrap();
        if mode == "rpc"
            || mode == "invalid"
            || mode == "readmission"
            || mode == "user_empty"
            || mode == "user_recorded"
        {
            let deadline = Instant::now() + Duration::from_secs(30);
            while !path.with_extension("release").exists() && Instant::now() < deadline {
                std::thread::sleep(Duration::from_millis(10));
            }
        }
        let code = if mode == "invalid" || mode == "readmission" {
            RelayErrorCode::InvalidState
        } else {
            RelayErrorCode::Internal
        };
        let response = mj_core::relay::RelayResponseEnvelope {
            request_id: request.request_id.clone(),
            protocol_version: request.protocol_version,
            body: mj_core::relay::relay_error(code, "injected quiesce refusal", false, None),
        };
        serde_json::to_writer(&mut *writer, &response).unwrap();
        writeln!(writer).unwrap();
        writer.flush().unwrap();
        return true;
    }
    if mode == "confirm"
        && path.with_extension("requested").exists()
        && matches!(request.request, RelayRequest::Status)
    {
        std::fs::write(path.with_extension("confirm"), b"confirm").unwrap();
        let deadline = Instant::now() + Duration::from_secs(30);
        while !path.with_extension("release").exists() && Instant::now() < deadline {
            std::thread::sleep(Duration::from_millis(10));
        }
    }
    false
}

/// See [`LATCH_RELAY_HOLD_COMMAND`]. Only the first matching request waits.
#[cfg(any(unix, windows))]
fn hold_named_relay_command(request: &mj_core::relay::RelayRequest) {
    let (Ok(command), Some(path)) = (
        std::env::var(LATCH_RELAY_HOLD_COMMAND),
        std::env::var_os(LATCH_RELAY_HOLD_PATH),
    ) else {
        return;
    };
    let matches = match request {
        mj_core::relay::RelayRequest::Submit {
            command: RelayCommand::BeginCheckpoint { .. },
            ..
        } => command == "begin_checkpoint",
        mj_core::relay::RelayRequest::Submit {
            command: RelayCommand::Close { .. },
            ..
        } => command == "close",
        _ => false,
    };
    let path = PathBuf::from(path);
    let reached = path.with_extension("reached");
    if !matches || reached.exists() {
        return;
    }
    std::fs::write(&reached, b"held").expect("record the held relay command");
    let release = path.with_extension("release");
    let deadline = Instant::now() + Duration::from_secs(30);
    while !release.exists() {
        assert!(
            Instant::now() < deadline,
            "the parent test never released the held {command}"
        );
        std::thread::sleep(Duration::from_millis(10));
    }
}

fn test_subagent_queue_path(relay_root: &Path) -> PathBuf {
    relay_root
        .parent()
        .expect("relay root parent")
        .join(LATCH_RELAY_SESSION)
        .join("subagents.json")
}
fn read_test_subagent_queue(path: &Path) -> serde_json::Value {
    match std::fs::read(path) {
        Ok(bytes) => serde_json::from_slice(&bytes).expect("parse fixture sub-agent queue"),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            serde_json::json!({"requests": {}, "results": {}})
        }
        Err(error) => panic!("read fixture sub-agent queue: {error}"),
    }
}
fn record_test_subagent_admission(relay_root: &Path, open: bool) {
    let queue_path = test_subagent_queue_path(relay_root);
    let mut queue = read_test_subagent_queue(&queue_path);
    let transitions = queue["admission_transitions"].as_array_mut().map(|items| {
        items.push(serde_json::Value::Bool(open));
    });
    if transitions.is_none() {
        queue["admission_transitions"] = serde_json::json!([open]);
    }
    queue["mutating_admission_open"] = serde_json::Value::Bool(open);
    mj_core::config::atomic_write(&queue_path, &serde_json::to_vec(&queue).unwrap())
        .expect("persist fake worker sub-agent admission");
}

/// Project-memory and live-sync connections run beside the session's own,
/// which owns the control journal. A worker serves them at the connection
/// layer, without the journal; these stand-ins have no such endpoints, so they
/// answer as `DurableRelay` does without opening a second journal writer.
/// Opening one is not read-only: it saves the snapshot and settles interrupted
/// work, so its journal diverges from the control connection's.
fn connection_only_refusal(
    request: &mj_core::relay::RelayRequestEnvelope,
) -> Option<mj_core::relay::RelayResponseEnvelope> {
    use mj_core::relay::RelayRequest;
    matches!(
        &request.request,
        RelayRequest::ProjectMemorySnapshot
            | RelayRequest::ProjectMemoryTransfer { .. }
            | RelayRequest::InstallProjectMemorySnapshot { .. }
            | RelayRequest::ReplaceProjectMemoryTree { .. }
            | RelayRequest::PrepareSync { .. }
            | RelayRequest::ReadSyncRange { .. }
            | RelayRequest::ReleaseSync { .. }
    )
    .then(|| mj_core::relay::RelayResponseEnvelope {
        request_id: request.request_id.clone(),
        protocol_version: request.protocol_version,
        body: mj_core::relay::relay_error(
            mj_core::relay::RelayErrorCode::InvalidState,
            "connection-only requests must be handled by the live relay transport",
            false,
            None,
        ),
    })
}

fn subagent_connection_response(
    request: &mj_core::relay::RelayRequestEnvelope,
) -> Option<mj_core::relay::RelayResponseEnvelope> {
    let queue_path =
        std::env::var_os(LATCH_RELAY_ROOT).map(|root| test_subagent_queue_path(Path::new(&root)));
    let mut queue = queue_path
        .as_ref()
        .map(|path| read_test_subagent_queue(path))
        .unwrap_or_else(|| serde_json::json!({"requests": {}, "results": {}}));
    let requests = || {
        queue["requests"]
            .as_object()
            .into_iter()
            .flat_map(|items| items.values())
            .map(|value| {
                serde_json::from_value::<mj_core::subagent::SubagentToolRequest>(value.clone())
                    .unwrap()
            })
            .collect::<Vec<_>>()
    };
    let results = || {
        queue["results"]
            .as_object()
            .into_iter()
            .flat_map(|items| items.values())
            .map(|value| {
                serde_json::from_value::<mj_core::subagent::SubagentToolResult>(value.clone())
                    .unwrap()
            })
            .collect::<Vec<_>>()
    };
    let payload = match &request.request {
        mj_core::relay::RelayRequest::PollSubagentQueue { acknowledged } => {
            mj_core::relay::RelayResponsePayload::SubagentQueue {
                page: mj_core::subagent::SubagentQueuePage {
                    sequence: acknowledged.unwrap_or(0) + 1,
                    peer_accepted_request_ids: Vec::new(),
                    changes: requests()
                        .into_iter()
                        .map(mj_core::subagent::SubagentQueueChange::Request)
                        .chain(results().iter().map(|result| {
                            mj_core::subagent::SubagentQueueChange::Completed(
                                mj_core::subagent::SubagentCompletion::from(result),
                            )
                        }))
                        .collect(),
                    has_more: false,
                },
            }
        }
        mj_core::relay::RelayRequest::SubagentRequests => {
            mj_core::relay::RelayResponsePayload::SubagentRequests {
                requests: requests(),
                results: results(),
            }
        }
        mj_core::relay::RelayRequest::ClaimSubagentRequests { request_ids } => {
            let held = requests()
                .into_iter()
                .map(|request| request.request_id)
                .collect::<std::collections::BTreeSet<_>>();
            mj_core::relay::RelayResponsePayload::SubagentRequestsClaimed {
                claimed: request_ids
                    .iter()
                    .filter(|id| held.contains(*id))
                    .cloned()
                    .collect(),
                peer_event_keys: Default::default(),
                peer_accepted_request_ids: Vec::new(),
                peer_may_have_delivered_request_ids: (request.protocol_version
                    >= mj_core::relay::RELAY_PEER_DELIVERY_EVIDENCE_PROTOCOL)
                    .then(Vec::new),
            }
        }
        mj_core::relay::RelayRequest::CompleteSubagentRequest { result } => {
            let path = queue_path.as_ref().expect("fixture queue root");
            queue["requests"]
                .as_object_mut()
                .unwrap()
                .remove(&result.request_id);
            queue["results"].as_object_mut().unwrap().insert(
                result.request_id.clone(),
                serde_json::to_value(result).unwrap(),
            );
            mj_core::config::atomic_write(path, &serde_json::to_vec(&queue).unwrap()).unwrap();
            use std::io::Write as _;
            writeln!(
                OpenOptions::new()
                    .create(true)
                    .append(true)
                    .open(path.with_extension("deliveries"))
                    .unwrap(),
                "{}",
                result.request_id
            )
            .unwrap();
            mj_core::relay::RelayResponsePayload::SubagentRequestCompleted
        }
        mj_core::relay::RelayRequest::SetSubagentAdmission { open } => {
            mj_core::relay::RelayResponsePayload::SubagentAdmissionChanged { open: *open }
        }
        // This fake's queue never changes and its relay is served elsewhere:
        // hold briefly, as the worker would, and report nothing new.
        mj_core::relay::RelayRequest::WaitForChange {
            after_ordinal,
            state_digest,
        } => {
            std::thread::sleep(std::time::Duration::from_millis(200));
            mj_core::relay::RelayResponsePayload::ChangeObserved {
                latest_ordinal: *after_ordinal,
                state_digest: state_digest.clone().unwrap_or_default(),
                subagent_queue_changed: !requests().is_empty() || !results().is_empty(),
                guardian_queue_changed: false,
                git_refs_changed: false,
            }
        }
        _ => return None,
    };
    Some(mj_core::relay::RelayResponseEnvelope {
        request_id: request.request_id.clone(),
        protocol_version: request.protocol_version,
        body: mj_core::relay::RelayResponseBody::Ok { payload },
    })
}

fn requests_checkpoint_release(request: &mj_core::relay::RelayRequestEnvelope) -> bool {
    matches!(
        &request.request,
        mj_core::relay::RelayRequest::Submit {
            command: RelayCommand::ReleaseCheckpoint { .. },
            ..
        }
    )
}
/// The answer a worker gives for a frame its own protocol cannot decode.
/// An older `RelayCommand` has no `release_checkpoint` variant, and the
/// enum denies unknown ones, so the request never reaches its relay.
fn unparseable_request_response(
    request: &mj_core::relay::RelayRequestEnvelope,
) -> mj_core::relay::RelayResponseEnvelope {
    mj_core::relay::RelayResponseEnvelope {
        request_id: request.request_id.clone(),
        protocol_version: request.protocol_version,
        body: mj_core::relay::RelayResponseBody::Error {
            error: mj_core::relay::RelayProtocolError {
                code: mj_core::relay::RelayErrorCode::InvalidRequest,
                message: "unknown variant `release_checkpoint`".into(),
                retryable: false,
                detail: None,
            },
        },
    }
}

/// Relay server half of the leased-submission tests. It does nothing unless
/// a parent test points it at a relay journal root.
pub fn serve_leased_relay() {
    let Some(root) = std::env::var_os(LEASED_RELAY_ROOT) else {
        return;
    };
    let memory_protocol = {
        let path = PathBuf::from(&root).join("memory-sync-protocol");
        path.exists().then(|| {
            std::fs::read_to_string(path)
                .unwrap()
                .parse::<u32>()
                .unwrap()
        })
    };
    // With `--nocapture` libtest writes `test <name> ... ` without a
    // trailing newline before the body runs. End that line first so it
    // cannot glue itself onto the first protocol frame.
    println!();
    // The journal opens only together with its owner lock, which is held from
    // the first session request to this process's exit.
    let mut owned: Option<(std::fs::File, crate::relay::DurableRelay)> = None;
    {
        let marker = std::env::var_os("MJ_TEST_BLOCKED_REVIEWER");
        let mut input = std::io::stdin().lock();
        let mut output = std::io::stdout().lock();
        let mut subagent_known_ids = std::collections::BTreeSet::new();
        // The queue files this connection last reported to a change wait.
        let mut reported_queue: Option<[Option<Vec<u8>>; 3]> = None;
        while let Some(request) = mj_core::relay::read_relay_frame(&mut input).unwrap() {
            use mj_core::relay::{
                RelayRequest, RelayResponseBody, RelayResponseEnvelope, RelayResponsePayload,
            };
            if matches!(request.request, RelayRequest::PollSubagentQueue { .. })
                && PathBuf::from(&root)
                    .join("disconnect-subagent-queue")
                    .exists()
            {
                return;
            }
            // One line per request, so a parent test can count round trips.
            {
                use std::io::Write as _;
                let mut log = std::fs::OpenOptions::new()
                    .create(true)
                    .append(true)
                    .open(PathBuf::from(&root).join(RELAY_REQUEST_LOG))
                    .unwrap();
                writeln!(log, "{}", request.request.method_name()).unwrap();
            }
            if PathBuf::from(&root).join("worker-unreachable").exists() {
                return;
            }
            if request.request.method_name() == "project_memory_transfer"
                && PathBuf::from(&root).join("drop-project-memory").exists()
            {
                return;
            }
            if matches!(
                &request.request,
                RelayRequest::Submit {
                    command: RelayCommand::SetQuotaRecovery { .. },
                    ..
                }
            ) {
                let blocked = PathBuf::from(&root).join("block-quota-submit");
                if blocked.exists() {
                    std::fs::write(
                        PathBuf::from(&root).join("quota-submit-waiting"),
                        b"waiting",
                    )
                    .unwrap();
                    while blocked.exists() {
                        std::thread::sleep(Duration::from_millis(5));
                    }
                }
            }
            let preparation: Option<mj_core::relay::HarnessPreparation> =
                std::fs::read(PathBuf::from(&root).join("preparation.json"))
                    .ok()
                    .map(|body| serde_json::from_slice(&body).unwrap());
            if preparation.is_some()
                && matches!(request.request, RelayRequest::SetSubagentAdmission { .. })
            {
                mj_core::relay::write_relay_frame(
                    &mut output,
                    &RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Error {
                            error: mj_core::relay::relay_protocol_error(
                                mj_core::relay::RelayErrorCode::InvalidState,
                                "harness preparation failed at harness-profile: missing staged Claude delegation server",
                                false,
                                None,
                            ),
                        },
                    },
                )
                .unwrap();
                continue;
            }
            if let RelayRequest::WaitForChange {
                after_ordinal,
                state_digest,
            } = &request.request
            {
                let blocked = PathBuf::from(&root).join("block-change-wait");
                while blocked.exists() {
                    if PathBuf::from(&root).join("worker-unreachable").exists() {
                        return;
                    }
                    std::thread::sleep(Duration::from_millis(5));
                }
                // Each connection to this fake is its own process, and only the
                // session's own connection may open the relay journal. So this
                // wait reports the relay as the controller named it and holds,
                // like the real worker, until the queue files it rereads change.
                let queue_files = || {
                    [
                        "subagent-request.json",
                        "subagent-result.json",
                        "guardian-request.json",
                    ]
                    .map(|name| std::fs::read(PathBuf::from(&root).join(name)).ok())
                };
                let deadline = std::time::Instant::now() + Duration::from_secs(2);
                let (queue_changed, guardian_queue_changed) = loop {
                    if PathBuf::from(&root).join("worker-unreachable").exists() {
                        return;
                    }
                    let queue = queue_files();
                    let subagent = reported_queue
                        .as_ref()
                        .is_none_or(|old| old[..2] != queue[..2]);
                    let guardian = queue[2].is_some()
                        && reported_queue.as_ref().is_none_or(|old| old[2] != queue[2]);
                    reported_queue = Some(queue);
                    if subagent || guardian || std::time::Instant::now() >= deadline {
                        break (subagent, guardian);
                    }
                    std::thread::sleep(Duration::from_millis(20));
                };
                mj_core::relay::write_relay_frame(
                    &mut output,
                    &RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok {
                            payload: RelayResponsePayload::ChangeObserved {
                                latest_ordinal: *after_ordinal,
                                state_digest: state_digest.clone().unwrap_or_default(),
                                subagent_queue_changed: queue_changed,
                                guardian_queue_changed,
                                git_refs_changed: false,
                            },
                        },
                    },
                )
                .unwrap();
                continue;
            }
            let history = match &request.request {
                RelayRequest::Hello { .. } => Some(RelayResponsePayload::Hello {
                    negotiated: memory_protocol.unwrap_or(mj_core::relay::RELAY_PROTOCOL_VERSION),
                    relay_version: "1.0.0".into(),
                    session_id: LEASED_RELAY_SESSION.into(),
                    worker_build: None,
                }),
                RelayRequest::CpuUsage => {
                    let path = PathBuf::from(&root).join("cpu-usage.json");
                    let usage = if path.exists() {
                        Some(serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap())
                    } else {
                        None
                    };
                    Some(RelayResponsePayload::CpuUsage { usage })
                }
                RelayRequest::SubagentRequests | RelayRequest::PollSubagentQueue { .. } => {
                    let path = PathBuf::from(&root).join("subagent-request.json");
                    let requests = if path.exists() {
                        vec![serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap()]
                    } else {
                        Vec::new()
                    };
                    let path = PathBuf::from(&root).join("subagent-result.json");
                    let results = if path.exists() {
                        vec![serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap()]
                    } else {
                        Vec::new()
                    };
                    if let RelayRequest::PollSubagentQueue { acknowledged } = &request.request {
                        use mj_core::subagent::{
                            SubagentCompletion, SubagentQueueChange, SubagentQueuePage,
                        };
                        let mut changes = requests
                            .into_iter()
                            .map(SubagentQueueChange::Request)
                            .chain(results.iter().map(|r| {
                                SubagentQueueChange::Completed(SubagentCompletion::from(r))
                            }))
                            .collect::<Vec<_>>();
                        let ids = changes
                            .iter()
                            .map(|c| c.request_id().to_owned())
                            .collect::<std::collections::BTreeSet<_>>();
                        changes.extend(subagent_known_ids.difference(&ids).map(|id| {
                            SubagentQueueChange::Retired {
                                request_id: id.clone(),
                            }
                        }));
                        subagent_known_ids = ids;
                        Some(RelayResponsePayload::SubagentQueue {
                            page: SubagentQueuePage {
                                sequence: acknowledged.unwrap_or(0) + 1,
                                changes,
                                has_more: false,
                                peer_accepted_request_ids: Vec::new(),
                            },
                        })
                    } else {
                        Some(RelayResponsePayload::SubagentRequests { requests, results })
                    }
                }
                RelayRequest::ClaimSubagentRequests { request_ids } => {
                    // This fake holds at most the one request in
                    // `subagent-request.json`, like a worker that claims a
                    // request before executing it.
                    let held = std::fs::read(PathBuf::from(&root).join("subagent-request.json"))
                        .ok()
                        .map(|bytes| {
                            serde_json::from_slice::<mj_core::subagent::SubagentToolRequest>(&bytes)
                                .unwrap()
                                .request_id
                        });
                    Some(RelayResponsePayload::SubagentRequestsClaimed {
                        claimed: request_ids
                            .iter()
                            .filter(|id| held.as_deref() == Some(id.as_str()))
                            .cloned()
                            .collect(),
                        peer_event_keys: Default::default(),
                        peer_accepted_request_ids: Vec::new(),
                        peer_may_have_delivered_request_ids: (request.protocol_version
                            >= mj_core::relay::RELAY_PEER_DELIVERY_EVIDENCE_PROTOCOL)
                            .then(Vec::new),
                    })
                }
                RelayRequest::CompleteSubagentRequest { result } => {
                    if PathBuf::from(&root)
                        .join("slow-delegation-delivery")
                        .exists()
                    {
                        std::thread::sleep(Duration::from_secs(6));
                    }
                    std::fs::write(
                        PathBuf::from(&root).join("subagent-result.json"),
                        serde_json::to_vec(result).unwrap(),
                    )
                    .unwrap();
                    let path = PathBuf::from(&root).join("subagent-request.json");
                    if path.exists() {
                        std::fs::remove_file(path).unwrap();
                    }
                    Some(RelayResponsePayload::SubagentRequestCompleted)
                }
                RelayRequest::GuardianRequests => {
                    let path = PathBuf::from(&root).join("guardian-request.json");
                    let requests = match std::fs::read(path) {
                        Ok(bytes) => {
                            let pending: mj_core::guardian::GuardianReviewRequest =
                                serde_json::from_slice(&bytes).unwrap();
                            vec![pending.for_protocol(request.protocol_version)]
                        }
                        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Vec::new(),
                        Err(error) => panic!("read stand-in guardian queue: {error}"),
                    };
                    Some(RelayResponsePayload::GuardianRequests { requests })
                }
                RelayRequest::CompleteGuardianRequest { result } => {
                    let path = PathBuf::from(&root).join("guardian-request.json");
                    if path.exists() {
                        let pending: mj_core::guardian::GuardianReviewRequest =
                            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
                        if pending.request_id == result.request_id {
                            mj_core::config::atomic_write(
                                &PathBuf::from(&root).join("guardian-result.json"),
                                &serde_json::to_vec(result).unwrap(),
                            )
                            .unwrap();
                            std::fs::remove_file(path).unwrap();
                        }
                    }
                    Some(RelayResponsePayload::GuardianRequestCompleted)
                }
                RelayRequest::HistoryRequests => {
                    let path = PathBuf::from(&root).join("history-request.json");
                    let requests = if path.exists() {
                        vec![
                            serde_json::from_slice::<mj_core::history::HistoryRequest>(
                                &std::fs::read(path).unwrap(),
                            )
                            .unwrap(),
                        ]
                    } else {
                        Vec::new()
                    };
                    Some(RelayResponsePayload::HistoryRequests { requests })
                }
                RelayRequest::SetSubagentAdmission { open } => {
                    let admission = PathBuf::from(&root).join("subagent-admission.json");
                    let mut state: serde_json::Value = std::fs::read(&admission)
                        .ok()
                        .and_then(|bytes| serde_json::from_slice(&bytes).ok())
                        .unwrap_or_else(|| serde_json::json!({"open": true, "calls": 0}));
                    state["open"] = serde_json::Value::Bool(*open);
                    state["calls"] =
                        serde_json::Value::from(state["calls"].as_u64().unwrap_or_default() + 1);
                    std::fs::write(&admission, serde_json::to_vec(&state).unwrap()).unwrap();
                    let marker = PathBuf::from(&root).join("drop-admission-open-reply-once");
                    if *open
                        && std::env::var_os(DROP_ADMISSION_OPEN_REPLY).is_some()
                        && !marker.exists()
                    {
                        std::fs::write(marker, b"dropped").unwrap();
                        return;
                    }
                    Some(RelayResponsePayload::SubagentAdmissionChanged { open: *open })
                }
                RelayRequest::CompleteHistoryRequest { result } => {
                    std::fs::write(
                        PathBuf::from(&root).join("history-result.json"),
                        serde_json::to_vec(result).unwrap(),
                    )
                    .unwrap();
                    std::fs::remove_file(PathBuf::from(&root).join("history-request.json"))
                        .unwrap();
                    Some(RelayResponsePayload::HistoryRequestCompleted)
                }
                _ => None,
            };
            if let Some(payload) = history {
                let protocol_version = match &payload {
                    RelayResponsePayload::Hello { negotiated, .. } => *negotiated,
                    _ => request.protocol_version,
                };
                mj_core::relay::write_relay_frame(
                    &mut output,
                    &RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version,
                        body: RelayResponseBody::Ok { payload },
                    },
                )
                .unwrap();
                continue;
            }
            if let Some(refusal) = connection_only_refusal(&request) {
                mj_core::relay::write_relay_frame(&mut output, &refusal).unwrap();
                continue;
            }
            // Each connection to this fake is its own process with its own
            // copy of the relay, where the real worker is one process that
            // holds `worker.lock`. So the session's connection owns the
            // journal the same way, and its successor waits here until the
            // connection it replaced has finished its last request and
            // exited: the client abandons a connection that timed out while
            // the fake is still holding that request. Only the owner opens
            // the journal, so it reads everything earlier owners wrote.
            let (_, relay) = owned.get_or_insert_with(|| {
                let lock = std::fs::OpenOptions::new()
                    .create(true)
                    .truncate(false)
                    .write(true)
                    .open(PathBuf::from(&root).join("journal-owner.lock"))
                    .expect("open the test relay journal's owner lock");
                lock.lock().expect("wait to own the test relay journal");
                let mut relay = crate::relay::DurableRelay::open(
                    std::path::Path::new(&root),
                    LEASED_RELAY_SESSION,
                    "1.0.0",
                )
                .expect("open the test relay journal");
                if PathBuf::from(&root).join("report-acp-ready").exists() {
                    relay.set_acp_ready(true);
                }
                if std::env::var_os(CLEAR_MAILBOX_CONTROL).is_some() {
                    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
                    if relay.operational_state().native_session_id.is_none() {
                        relay
                            .record_observation(mj_core::relay::RelayObservation::SessionOpened {
                                native_session_id: "original".into(),
                                resumed: false,
                                native_continuity_lost: false,
                                replaced_unused_native_session_id: None,
                            })
                            .unwrap();
                    }
                }
                if PathBuf::from(&root)
                    .join("disconnect-subagent-queue")
                    .exists()
                {
                    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Claude);
                }
                if std::env::var_os(RELAY_SESSION_CONFIGURED).is_some() {
                    // What a worker records once its harness session is open, so the
                    // relay reports no work in flight.
                    relay
                        .record_observation(mj_core::relay::RelayObservation::SessionConfigured {
                            config_options: if std::env::var_os("MJ_TEST_MODEL_POLICY").is_some() {
                                policy_test_options()
                            } else {
                                vec![]
                            },
                        })
                        .expect("record the configured harness session");
                    if std::env::var_os("MJ_TEST_MODEL_POLICY").is_some() {
                        relay
                            .record_observation(mj_core::relay::RelayObservation::SessionOpened {
                                native_session_id: "policy-native".into(),
                                resumed: false,
                                native_continuity_lost: false,
                                replaced_unused_native_session_id: None,
                            })
                            .unwrap();
                    }
                }
                (lock, relay)
            });
            let complete_clear = PathBuf::from(&root).join("complete-clear");
            if std::env::var_os(CLEAR_MAILBOX_CONTROL).is_some() && complete_clear.exists() {
                std::fs::remove_file(complete_clear).unwrap();
                relay
                    .record_command_completed(
                        "clear-request",
                        mj_core::relay::RelayCommandOutcome::ContextCleared {
                            native_session_id: "replacement".into(),
                            memory: None,
                        },
                    )
                    .unwrap();
            }
            let starts_clear = matches!(
                &request.request,
                RelayRequest::Submit {
                    command: RelayCommand::ClearContext,
                    ..
                }
            );
            // This fake edits the state below, after the relay digested it, so
            // it cannot vouch for a digest: every attach gets the whole state.
            let mut request = request;
            if preparation.is_some()
                && let RelayRequest::Attach {
                    known_state_digest, ..
                } = &mut request.request
            {
                *known_state_digest = None;
            }
            let mut response =
                if let mj_core::relay::RelayRequest::Reviewer { role, .. } = &request.request {
                    if let Some(marker) = &marker
                        && role.as_deref() == Some("slow")
                    {
                        std::fs::write(marker, b"started").unwrap();
                        std::io::copy(&mut input, &mut std::io::sink()).unwrap();
                        std::fs::write(marker, b"disconnected").unwrap();
                        return;
                    }
                    mj_core::relay::RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: mj_core::relay::RelayResponseBody::Ok {
                            payload: mj_core::relay::RelayResponsePayload::ReviewBaselineAdvanced,
                        },
                    }
                } else if let RelayRequest::SetOperatorAway { away, revision } = &request.request {
                    use std::io::Write as _;
                    let mut log = std::fs::OpenOptions::new()
                        .create(true)
                        .append(true)
                        .open(PathBuf::from(&root).join("operator-presence.log"))
                        .unwrap();
                    writeln!(log, "{revision} {away}").unwrap();
                    mj_core::relay::RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok {
                            payload: RelayResponsePayload::Status(relay.operational_state()),
                        },
                    }
                } else {
                    let wire_protocol = request.protocol_version;
                    let mut request = request;
                    if memory_protocol.is_some() {
                        // This scoped peer speaks its advertised wire version,
                        // while the in-process relay retains its strict current protocol.
                        request.protocol_version = mj_core::relay::RELAY_PROTOCOL_VERSION;
                    }
                    let mut response = relay.handle(request);
                    if memory_protocol.is_some() {
                        response.protocol_version = wire_protocol;
                    }
                    response
                };
            if starts_clear && std::env::var_os(CLEAR_MAILBOX_CONTROL).is_some() {
                relay.claim_pending_commands(true).unwrap();
            }
            if let Some(preparation) = preparation {
                relay.dispatch_preparation_lifecycle().unwrap();
                let state = match &mut response.body {
                    RelayResponseBody::Ok {
                        payload: RelayResponsePayload::Status(state),
                    } => Some(state),
                    RelayResponseBody::Ok {
                        payload:
                            RelayResponsePayload::Attached {
                                state,
                                state_digest,
                                ..
                            },
                    } => {
                        *state_digest = None;
                        Some(state)
                    }
                    _ => None,
                };
                if let Some(state) = state {
                    state.harness_preparation = Some(preparation);
                    if let Ok(shell) =
                        std::fs::read(PathBuf::from(&root).join("active-user-shell.json"))
                    {
                        state.active_user_shells = vec![serde_json::from_slice(&shell).unwrap()];
                    }
                }
            }
            mj_core::relay::write_relay_frame(&mut output, &response).unwrap();
        }
    }
}

fn policy_test_options() -> Vec<agent_client_protocol::v1::schema::SessionConfigOption> {
    use agent_client_protocol::v1::schema::*;
    vec![
        SessionConfigOption::select(
            "provider-model",
            "Model",
            "current",
            SessionConfigSelectOptions::Ungrouped(
                ["current", "allowed", "hidden"]
                    .map(|value| SessionConfigSelectOption::new(value, value))
                    .to_vec(),
            ),
        )
        .category(SessionConfigOptionCategory::Model),
    ]
}

/// Seed a completed context clear in a stand-in worker's real relay journal.
pub fn seed_context_clear(root: &Path, old: &str, new: &str) {
    use mj_core::relay::{
        RelayCommand, RelayCommandOutcome, RelayObservation, RelayRequest, RelayRequestEnvelope,
    };
    let mut relay = crate::relay::DurableRelay::open(root, LEASED_RELAY_SESSION, "test").unwrap();
    relay
        .record_observation(RelayObservation::SessionOpened {
            native_session_id: old.into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        })
        .unwrap();
    relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Codex);
    relay.set_acp_ready(true);
    let command_id = mj_core::relay::new_command_id("clear").unwrap();
    let response = relay.handle(RelayRequestEnvelope {
        request_id: "clear-request".into(),
        protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
        request: RelayRequest::Submit {
            command_id: command_id.clone(),
            command: RelayCommand::ClearContext,
        },
    });
    assert!(
        matches!(response.body, mj_core::relay::RelayResponseBody::Ok { .. }),
        "{response:?}"
    );
    relay.claim_pending_commands(true).unwrap();
    relay
        .record_command_completed(
            &command_id,
            RelayCommandOutcome::ContextCleared {
                native_session_id: new.into(),
                memory: None,
            },
        )
        .unwrap();
}

/// The source relay journal an in-place move starts from.
pub fn seed_source_relay(worker_root: &Path) -> PathBuf {
    let source_relay = worker_root.parent().unwrap().join("source-relay");
    std::fs::create_dir_all(&source_relay).unwrap();
    std::fs::write(
        source_relay.join("staged-worker-root"),
        worker_root.to_string_lossy().as_bytes(),
    )
    .unwrap();
    let mut seed =
        crate::relay::DurableRelay::open(&source_relay, LATCH_RELAY_SESSION, "1.0.0").unwrap();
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
    source_relay
}

/// Leave `operation_id`'s dispatch hold on the source relay, with its reload
/// started when `reload_started`: what a worker holds after a Move's reply was
/// lost.
pub fn seed_in_place_hold(source_relay: &Path, operation_id: &str, reload_started: bool) {
    let mut relay =
        crate::relay::DurableRelay::open(source_relay, LATCH_RELAY_SESSION, "1.0.0").unwrap();
    let store = relay.operational_state().store_id.unwrap();
    let held = relay.handle(mj_core::relay::RelayRequestEnvelope {
        request_id: "seed-hold".into(),
        protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
        request: mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch {
            operation_id: operation_id.into(),
            expected_store_id: store.clone(),
        },
    });
    assert!(matches!(
        held.body,
        mj_core::relay::RelayResponseBody::Ok { .. }
    ));
    if reload_started {
        relay
            .admit_in_place_harness_restart(operation_id, &store)
            .unwrap();
        relay
            .mark_in_place_harness_restarted(operation_id, &store)
            .unwrap();
    }
}

/// Leave `operation_id`'s hold with its reload failed after commit.
pub fn seed_failed_after_commit_hold(source_relay: &Path, operation_id: &str) {
    seed_in_place_hold(source_relay, operation_id, false);
    let mut relay =
        crate::relay::DurableRelay::open(source_relay, LATCH_RELAY_SESSION, "1.0.0").unwrap();
    let store = relay.operational_state().store_id.unwrap();
    relay
        .mark_in_place_harness_failed_after_commit(operation_id, &store, "startup failed".into())
        .unwrap();
}

/// Keep a stand-in harness's real responder registration alive across relay requests.
pub fn keep_question_live(
    relay: &crate::relay::DurableRelay,
    question: mj_core::elicitation::ElicitationRequest,
) -> Box<dyn Send> {
    relay.operator_away.keep_fixture_question_live(question)
}

fn inspect_relay_with_live_retry(
    root: &Path,
    include_events: bool,
) -> anyhow::Result<
    Option<(
        mj_core::relay::RelaySnapshot,
        Vec<mj_core::relay::RelayEvent>,
    )>,
> {
    for attempt in 0..10 {
        match crate::relay::db::inspect_read_only(root, include_events) {
            Ok(value) => return Ok(value),
            Err(crate::relay::inspect::InspectError::Unsupported(version)) => {
                anyhow::bail!("unsupported relay schema version {version}");
            }
            Err(crate::relay::inspect::InspectError::InUse) => {
                anyhow::bail!("relay root is in use");
            }
            Err(crate::relay::inspect::InspectError::Other(error)) => {
                if attempt < 9 && root.join(mj_core::relay::RELAY_DB_FILE).exists() {
                    std::thread::sleep(Duration::from_millis(10));
                    continue;
                }
                return Err(error);
            }
        }
    }
    unreachable!()
}

/// Read the authoritative relay snapshot from a worker root (SQLite `relay.db`
/// with read-only WAL copy support, falling back to legacy `relay-state.json`).
pub fn read_relay_snapshot(root: &Path) -> anyhow::Result<mj_core::relay::RelaySnapshot> {
    if let Some((snapshot, _)) = inspect_relay_with_live_retry(root, false)? {
        return Ok(snapshot);
    }
    let bytes = std::fs::read(root.join(mj_core::relay::RELAY_STATE_FILE))?;
    Ok(serde_json::from_slice(&bytes)?)
}

/// Read retained relay events from a worker root (SQLite `outbox_events` with
/// read-only WAL copy support, falling back to legacy `relay-journal/active.jsonl`).
pub fn read_relay_events(root: &Path) -> anyhow::Result<Vec<mj_core::relay::RelayEvent>> {
    if let Some((_, events)) = inspect_relay_with_live_retry(root, true)? {
        return Ok(events);
    }
    let text = std::fs::read_to_string(
        root.join(mj_core::relay::RELAY_JOURNAL_DIR)
            .join("active.jsonl"),
    )?;
    text.lines()
        .filter(|line| !line.trim().is_empty())
        .map(|line| Ok(serde_json::from_str(line)?))
        .collect()
}

/// Open the relay at `root`, apply a test mutation to its snapshot, and persist
/// it durably through the active storage engine.
pub fn mutate_relay_snapshot(
    root: &Path,
    session_id: &str,
    mutate: impl FnOnce(&mut mj_core::relay::RelaySnapshot),
) -> anyhow::Result<()> {
    let mut relay = crate::relay::DurableRelay::open(root, session_id, "1.0.0")?;
    relay.mutate_snapshot_for_stand_in(mutate)
}
