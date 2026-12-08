use super::*;
use tracing::{Instrument, instrument::WithSubscriber};

pub(super) fn is_empty_drain(relay: &RelayCell, envelope: &RelayRequestEnvelope) -> bool {
    if envelope.protocol_version != mj_core::relay::RELAY_PROTOCOL_VERSION
        || envelope.request_id.trim().is_empty()
        || envelope.request_id.len() > 256
    {
        return false;
    }
    if let RelayRequest::DrainMailbox {
        hook_event,
        conversation_id,
        ..
    } = &envelope.request
    {
        !crate::relay::view::drain_needs_lock(
            &relay.drain_gate(),
            hook_event,
            conversation_id.as_deref(),
        )
    } else {
        false
    }
}

#[cfg(all(test, unix))]
pub(crate) async fn handle_request(
    relay: &Arc<RelayCell>,
    envelope: RelayRequestEnvelope,
    harness_preparation: Option<mj_core::relay::HarnessPreparation>,
) -> Result<RelayResponseEnvelope> {
    let empty_drain = is_empty_drain(relay, &envelope);
    handle_request_with_gate(relay, envelope, harness_preparation, empty_drain, None).await
}

pub(super) async fn live_sync_response(
    relay: &Arc<RelayCell>,
    envelope: RelayRequestEnvelope,
    active: &mut Option<super::live_sync::PreparedSync>,
) -> RelayResponseEnvelope {
    let code = if matches!(envelope.request, RelayRequest::PrepareSync { .. }) {
        RelayErrorCode::InvalidState
    } else {
        RelayErrorCode::InvalidRequest
    };
    let request = envelope.clone();
    let rejection = relay
        .read(move |relay| relay.envelope_rejection(&request))
        .await;
    let body = if let Some(body) = rejection {
        body
    } else {
        let result = match envelope.request {
            RelayRequest::PrepareSync {
                known,
                repositories,
                report_directories,
            } => match relay.live_sync.clone().try_lock_owned() {
                Err(_) => Err(anyhow::anyhow!("a live sync is already prepared")),
                Ok(permit) => {
                    let capture = relay
                        .read(|guard| {
                            guard.live_sync_fields().map(|fields| {
                                (
                                    guard.root().to_owned(),
                                    guard.operational_state().native_session_id,
                                    fields,
                                )
                            })
                        })
                        .await;
                    match capture {
                        Err(error) => Err(error),
                        Ok((root, native_id, fields)) => {
                            match mj_core::runtime::spawn_blocking(move || {
                                super::live_sync::prepare(
                                    &root,
                                    known,
                                    repositories,
                                    report_directories,
                                    fields,
                                    native_id,
                                    permit,
                                )
                            })
                            .await
                            {
                                Ok(Ok((prepared, response))) => {
                                    *active = Some(prepared);
                                    Ok(response)
                                }
                                Ok(Err(error)) => Err(error),
                                Err(error) => Err(error.into()),
                            }
                        }
                    }
                }
            },
            RelayRequest::ReadSyncRange {
                prepare_id,
                file,
                offset,
                len,
            } => {
                if let Some(prepared) = active.take() {
                    match mj_core::runtime::spawn_blocking(move || {
                        let result =
                            super::live_sync::read(&prepared, &prepare_id, &file, offset, len);
                        (prepared, result)
                    })
                    .await
                    {
                        Ok((prepared, result)) => {
                            *active = Some(prepared);
                            result
                        }
                        Err(error) => Err(error.into()),
                    }
                } else {
                    Err(anyhow::anyhow!("unknown prepare id"))
                }
            }
            RelayRequest::ReleaseSync { prepare_id } => {
                if let Some(prepared) = active.take() {
                    match mj_core::runtime::spawn_blocking(move || {
                        let result = super::live_sync::release(&prepared, &prepare_id);
                        let retained = if result.is_err() {
                            Some(prepared)
                        } else {
                            drop(prepared);
                            None
                        };
                        (retained, result)
                    })
                    .await
                    {
                        Ok((retained, result)) => {
                            *active = retained;
                            result
                        }
                        Err(error) => Err(error.into()),
                    }
                } else {
                    Err(anyhow::anyhow!("unknown prepare id"))
                }
            }
            _ => unreachable!(),
        };
        match result {
            Ok(payload) => RelayResponseBody::Ok { payload },
            Err(error) => compaction_error(code, &format!("{error:#}")),
        }
    };
    RelayResponseEnvelope {
        request_id: envelope.request_id,
        protocol_version: envelope.protocol_version,
        body,
    }
}

/// Answer one relay request, keeping the relay lock for exactly as long as
/// the request needs it.
///
/// Every request but attach is a bounded mutation of durable state and is
/// served under the lock. Attach is not: validating a controller's cursor
/// can decompress a sealed segment and the reply carries up to a
/// [`mj_core::relay::RELAY_REPLAY_BYTE_BUDGET`] page read from disk, and
/// a controller catching up over a long offline history asks for page
/// after page. Holding the lock across that stalls the coordinator's
/// `record_runtime_event`, and once its bounded event channel fills the
/// agent's turn stalls with it. So attach captures a plan under the lock
/// and does its reading on a blocking thread with the lock released.
pub(crate) async fn handle_request_with_gate(
    relay: &Arc<RelayCell>,
    envelope: RelayRequestEnvelope,
    harness_preparation: Option<mj_core::relay::HarnessPreparation>,
    empty_drain: bool,
    mutation_guard: Option<Arc<crate::relay::RequestMutationGuard>>,
) -> Result<RelayResponseEnvelope> {
    let started = std::time::Instant::now();
    let method = envelope.request.method_name();
    if empty_drain {
        // Read the published gate: a relay write can be stalled for the whole
        // sync, and an empty hook drain must still answer without the writer.
        if relay.drain_gate().quiesced {
            return Ok(RelayResponseEnvelope {
                request_id: envelope.request_id,
                protocol_version: envelope.protocol_version,
                body: compaction_error(RelayErrorCode::InvalidState, "relay session is quiescing"),
            });
        }
        tracing::debug!(
            method,
            lock_wait_us = 0u64,
            total_us = started.elapsed().as_micros() as u64,
            "relay request timing"
        );
        return Ok(RelayResponseEnvelope {
            request_id: envelope.request_id,
            protocol_version: envelope.protocol_version,
            body: RelayResponseBody::Ok {
                payload: RelayResponsePayload::MailboxDrained {
                    lease_id: None,
                    text: None,
                    count: 0,
                    contexts: Vec::new(),
                },
            },
        });
    }

    let attach_envelope = envelope.clone();
    let lock_started = std::time::Instant::now();
    let (lock_wait_us, raw, response, before, after) = relay
        .write(move |guard| {
            let _mutation_guard = mutation_guard;
            let waited_us = lock_started.elapsed().as_micros() as u64;
            let before = guard.timing;
            match guard.take_raw_attach(&envelope, harness_preparation.clone()) {
                Ok(Some(raw)) => (waited_us, Some(raw), None, before, guard.timing),
                Ok(None) => {
                    let response =
                        guard.handle_with_preparation(envelope, None, harness_preparation);
                    (waited_us, None, Some(response), before, guard.timing)
                }
                Err(error) => {
                    let protocol_error = if let (
                        Some(corrupt),
                        RelayRequest::Attach {
                            after_ordinal,
                            after_digest,
                            ..
                        },
                    ) = (
                        error.downcast_ref::<crate::relay::db::UnreadableRelayOutbox>(),
                        &envelope.request,
                    ) {
                        guard
                            .desynchronized_after_unreadable_outbox(
                                *after_ordinal,
                                after_digest,
                                corrupt.recover_after,
                                corrupt.detail.clone(),
                            )
                            .unwrap_or_else(internal_relay_error)
                    } else {
                        internal_relay_error(error)
                    };
                    (
                        waited_us,
                        None,
                        Some(RelayResponseEnvelope {
                            request_id: envelope.request_id,
                            protocol_version: envelope.protocol_version,
                            body: RelayResponseBody::Error {
                                error: protocol_error,
                            },
                        }),
                        before,
                        guard.timing,
                    )
                }
            }
        })
        .await;
    let response = match raw {
        Some(raw) => match mj_core::runtime::spawn_blocking(move || raw.finish())
            .await
            .context("assemble relay replay page")?
        {
            Ok(response) => response,
            Err(error) => {
                let protocol_error = if let (
                    Some(corrupt),
                    RelayRequest::Attach {
                        after_ordinal,
                        after_digest,
                        ..
                    },
                ) = (
                    error.downcast_ref::<crate::relay::db::UnreadableRelayOutbox>(),
                    &attach_envelope.request,
                ) {
                    let recover_after = corrupt.recover_after;
                    let detail = corrupt.detail.clone();
                    let after_ordinal = *after_ordinal;
                    let after_digest = after_digest.clone();
                    relay
                        .read(move |r| {
                            r.desynchronized_after_unreadable_outbox(
                                after_ordinal,
                                &after_digest,
                                recover_after,
                                detail,
                            )
                        })
                        .await
                        .unwrap_or_else(internal_relay_error)
                } else {
                    internal_relay_error(error)
                };
                RelayResponseEnvelope {
                    request_id: attach_envelope.request_id,
                    protocol_version: attach_envelope.protocol_version,
                    body: RelayResponseBody::Error {
                        error: protocol_error,
                    },
                }
            }
        },
        None => response.expect("raw attach or direct response"),
    };
    let total_us = started.elapsed().as_micros() as u64;
    let error = matches!(response.body, RelayResponseBody::Error { .. });
    macro_rules! log_timing {
        ($level:ident) => {
            tracing::$level!(
                method,
                total_us,
                lock_wait_us,
                stage_clone_us = (after.stage_clone_us - before.stage_clone_us) as u64,
                budget_serialize_us =
                    (after.budget_serialize_us - before.budget_serialize_us) as u64,
                journal_sync_us = (after.journal_sync_us - before.journal_sync_us) as u64,
                snapshot_persist_us =
                    (after.snapshot_persist_us - before.snapshot_persist_us) as u64,
                journal_appends = after.journal_appends,
                snapshot_persists = after.snapshot_persists,
                acknowledge_snapshot_persists = after.acknowledge_snapshot_persists,
                drain_mailbox_persists = after.drain_mailbox_persists,
                ack_mailbox_persists = after.ack_mailbox_persists,
                agent_message_chunk_appends = after.agent_message_chunk_appends,
                error,
                "relay request timing"
            );
        };
    }
    if total_us >= 100_000 || error {
        log_timing!(info);
    } else {
        log_timing!(debug);
    }
    Ok(response)
}

pub(crate) async fn review_capture_response(
    envelope: RelayRequestEnvelope,
    capture: Option<Arc<ReviewCapture>>,
) -> RelayResponseEnvelope {
    let body = match capture {
        Some(capture) => {
            let RelayRequest::Reviewer { mut request, .. } = envelope.request else {
                unreachable!("review_capture_response only serves capture requests");
            };
            if envelope.protocol_version < mj_core::relay::RELAY_STACKED_REVIEW_PROTOCOL
                && let mj_core::relay::ReviewerRequest::CaptureDelta { default_base, .. } =
                    &mut request
            {
                *default_base = true;
            }
            match capture.handle(request).await {
                Ok(body) => body,
                Err(error) => compaction_error(RelayErrorCode::InvalidState, &format!("{error:#}")),
            }
        }
        None => compaction_error(
            RelayErrorCode::InvalidState,
            "review capture is unavailable",
        ),
    };
    RelayResponseEnvelope {
        request_id: envelope.request_id,
        protocol_version: envelope.protocol_version,
        body,
    }
}

pub(crate) fn compaction_error(code: RelayErrorCode, message: &str) -> RelayResponseBody {
    RelayResponseBody::Error {
        error: RelayProtocolError {
            code,
            message: message.to_owned(),
            retryable: false,
            detail: None,
        },
    }
}

pub(crate) async fn elicitation_response(
    envelope: RelayRequestEnvelope,
    commands: Option<&mpsc::Sender<CommandRequest>>,
    relay: &Arc<RelayCell>,
) -> RelayResponseEnvelope {
    let protocol_version = envelope.protocol_version;
    let request_id = envelope.request_id;
    let RelayRequest::RespondElicitation {
        elicitation_id,
        response,
    } = envelope.request
    else {
        unreachable!("elicitation_response only serves form answers")
    };
    if relay.read(|relay| relay.is_quiesced()).await {
        return RelayResponseEnvelope {
            request_id,
            protocol_version,
            body: compaction_error(RelayErrorCode::InvalidState, "relay session is quiescing"),
        };
    }
    let body = match commands {
        None => compaction_error(
            RelayErrorCode::InvalidState,
            "session is closed; no ACP runtime can answer the elicitation",
        ),
        Some(commands) => {
            let (resolved, resolution) = tokio::sync::oneshot::channel();
            let admitted_id = elicitation_id.clone();
            let permit = commands.clone().reserve_owned().await;
            let accepted = match permit {
                Ok(permit) => {
                    relay
                        .write(move |relay| {
                            if relay.is_quiesced() {
                                return Err((
                                    RelayErrorCode::InvalidState,
                                    "relay session is quiescing".to_owned(),
                                ));
                            }
                            relay.spoil_checkpoint_cut().map_err(|error| {
                                (RelayErrorCode::Internal, format!("{error:#}"))
                            })?;
                            permit.send(CommandRequest::ResolveElicitation {
                                elicitation_id: admitted_id,
                                response,
                                resolved,
                            });
                            Ok(())
                        })
                        .await
                }
                Err(_) => Err((
                    RelayErrorCode::Internal,
                    "ACP runtime stopped before accepting the elicitation answer".to_owned(),
                )),
            };
            match accepted {
                Ok(()) => match resolution.await {
                    Ok(Ok(())) => RelayResponseBody::Ok {
                        payload: RelayResponsePayload::ElicitationResolved { elicitation_id },
                    },
                    Ok(Err(message)) => compaction_error(RelayErrorCode::InvalidState, &message),
                    Err(_) => compaction_error(
                        RelayErrorCode::Internal,
                        "ACP runtime stopped before resolving the elicitation",
                    ),
                },
                Err((code, message)) => compaction_error(code, &message),
            }
        }
    };
    RelayResponseEnvelope {
        request_id,
        protocol_version,
        body,
    }
}

pub(crate) async fn background_task_stop_response(
    envelope: RelayRequestEnvelope,
    commands: Option<&mpsc::Sender<CommandRequest>>,
    relay: &Arc<RelayCell>,
) -> RelayResponseEnvelope {
    let protocol_version = envelope.protocol_version;
    let request_id = envelope.request_id;
    let RelayRequest::StopBackgroundTask { background_task_id } = envelope.request else {
        unreachable!("background_task_stop_response only serves task stops")
    };
    if relay.read(|relay| relay.is_quiesced()).await {
        return RelayResponseEnvelope {
            request_id,
            protocol_version,
            body: compaction_error(RelayErrorCode::InvalidState, "relay session is quiescing"),
        };
    }
    let body = if let Some(commands) = commands {
        match commands.clone().reserve_owned().await {
            Err(_) => compaction_error(
                RelayErrorCode::Internal,
                "ACP runtime stopped before accepting the background task stop",
            ),
            Ok(permit) => {
                let task_id = background_task_id.clone();
                let (resolved, resolution) = tokio::sync::oneshot::channel();
                let admitted = relay
                    .write(move |relay| -> Result<_> {
                        anyhow::ensure!(!relay.is_quiesced(), "relay session is quiescing");
                        let target = relay.background_task_stop_target(&task_id)?;
                        let claude_task_id = match &target {
                            mj_core::relay::BackgroundTaskStopTarget::AirAsyncTask {
                                session_id,
                                task_id,
                            } => Some((session_id.clone(), task_id.clone())),
                            _ => None,
                        };
                        if let Err(error) = relay.spoil_checkpoint_cut() {
                            if let Some((session_id, task_id)) = &claude_task_id {
                                relay.claude_stop_not_sent(session_id, task_id);
                            }
                            return Err(error);
                        }
                        permit.send(CommandRequest::StopBackgroundTask { target, resolved });
                        Ok(claude_task_id)
                    })
                    .await;
                match admitted {
                    Err(error) => {
                        compaction_error(RelayErrorCode::InvalidState, &format!("{error:#}"))
                    }
                    Ok(claude_task_id) => match resolution.await {
                        Ok(Ok(())) => RelayResponseBody::Ok {
                            payload: RelayResponsePayload::BackgroundTaskStopRequested {
                                background_task_id,
                            },
                        },
                        other => {
                            if let Some((session_id, task_id)) = claude_task_id {
                                relay
                                    .write(move |relay| {
                                        relay.claude_stop_not_sent(&session_id, &task_id)
                                    })
                                    .await;
                            }
                            match other {
                                Ok(Err(message)) => {
                                    compaction_error(RelayErrorCode::InvalidState, &message)
                                }
                                Err(_) => compaction_error(
                                    RelayErrorCode::Internal,
                                    "ACP runtime stopped before resolving the background task stop",
                                ),
                                Ok(Ok(())) => unreachable!(),
                            }
                        }
                    },
                }
            }
        }
    } else {
        compaction_error(
            RelayErrorCode::InvalidState,
            "session is closed; no ACP runtime can stop the background task",
        )
    };
    RelayResponseEnvelope {
        request_id,
        protocol_version,
        body,
    }
}

/// Serve a credential or skills request against this relay's own harness
/// home. File work runs on a blocking thread so neither the socket task
/// nor the ACP coordinator is stalled by filesystem I/O.
pub(crate) async fn credential_response(
    envelope: RelayRequestEnvelope,
    credentials: &std::result::Result<CredentialEndpoint, String>,
    relay_root: &std::path::Path,
    login_identity: &crate::acp::ClaudeLoginIdentity,
) -> RelayResponseEnvelope {
    let body = match credentials {
        Err(message) => RelayResponseBody::Error {
            error: RelayProtocolError {
                code: RelayErrorCode::InvalidState,
                message: message.clone(),
                retryable: false,
                detail: None,
            },
        },
        Ok(endpoint) => {
            let endpoint = endpoint.clone();
            let github_token_path = relay_root.join("github-token");
            let result = match &envelope.request {
                RelayRequest::CredentialState => {
                    let _installation = login_identity.installation().await;
                    Ok(read_held_login(&endpoint, login_identity)
                        .await
                        .map(|snapshot| credential_state_payload(&snapshot)))
                }
                RelayRequest::InstallCredentials { data } => {
                    Ok(apply_install_credentials(&endpoint, data, login_identity).await)
                }
                request => {
                    let request = request.clone();
                    mj_core::runtime::spawn_blocking(move || {
                        apply_credential_request_at(&endpoint, &github_token_path, &request)
                    })
                    .await
                }
            };
            match result {
                Ok(Ok(payload)) => RelayResponseBody::Ok { payload },
                Ok(Err(error)) => RelayResponseBody::Error {
                    error: RelayProtocolError {
                        code: RelayErrorCode::InvalidRequest,
                        message: format!("{error:#}"),
                        retryable: false,
                        detail: None,
                    },
                },
                Err(error) => RelayResponseBody::Error {
                    error: RelayProtocolError {
                        code: RelayErrorCode::Internal,
                        message: format!("credential task stopped: {error}"),
                        retryable: true,
                        detail: None,
                    },
                },
            }
        }
    };
    RelayResponseEnvelope {
        request_id: envelope.request_id,
        protocol_version: envelope.protocol_version,
        body,
    }
}

async fn apply_install_credentials(
    endpoint: &CredentialEndpoint,
    data: &str,
    login_identity: &crate::acp::ClaudeLoginIdentity,
) -> Result<RelayResponsePayload> {
    use base64::Engine as _;
    use base64::engine::general_purpose::STANDARD as BASE64;
    use mj_core::credentials::{MAX_CREDENTIAL_BYTES, validate_credential_payload};

    if data.len() > MAX_CREDENTIAL_BYTES * 2 {
        bail!("credential payload is above the {MAX_CREDENTIAL_BYTES} byte limit");
    }
    let bytes = BASE64
        .decode(data.as_bytes())
        .context("decode credential payload")?;
    validate_credential_payload(endpoint.harness, &bytes)?;
    // File commit and identity publication have the same owner and order,
    // including when several clients install credentials concurrently.
    let _installation = login_identity.installation().await;
    let written = if endpoint.harness.keeps_logins_in_database() {
        let marker = endpoint.marker.clone();
        let harness = endpoint.harness;
        mj_core::runtime::spawn_blocking(move || {
            mj_core::credentials::write_credential_file(harness, &marker, &bytes)
        })
        .await
        .context("credential write task stopped")
        .and_then(|result| result)
    } else {
        mj_core::credentials::install_session_credentials(
            endpoint.harness,
            &endpoint.marker,
            &bytes,
        )
        .await
        .map(|_| ())
    };
    let read_back = read_held_login(endpoint, login_identity).await;
    written.with_context(|| format!("install credentials at {}", endpoint.marker.display()))?;
    read_back.map(|snapshot| credential_state_payload(&snapshot))
}

/// Read what the harness holds under the same worker lock as installation.
/// A failed read clears the observation so a previously held login cannot
/// masquerade as evidence about the result of this install.
async fn read_held_login(
    endpoint: &CredentialEndpoint,
    login_identity: &crate::acp::ClaudeLoginIdentity,
) -> Result<mj_core::credentials::CredentialSnapshot> {
    let marker = endpoint.marker.clone();
    let kind = endpoint.harness;
    let read = mj_core::runtime::spawn_blocking(move || {
        mj_core::credentials::read_credential_file(kind, &marker)
    })
    .await
    .context("credential read-back task stopped")
    .and_then(|result| result);
    if kind == HarnessKind::Claude {
        login_identity.installed(
            read.as_ref().ok().and_then(|(_, bytes)| {
                mj_core::credentials::claude_access_token_fingerprint(bytes)
            }),
        );
    } else {
        login_identity.observe_file(
            read.as_ref()
                .ok()
                .and_then(|(snapshot, _)| snapshot.present.then(|| snapshot.fingerprint.clone())),
        );
    }
    read.map(|(snapshot, _)| snapshot)
}

pub(crate) async fn observe_initial_login(
    endpoint: &CredentialEndpoint,
    login_identity: &crate::acp::ClaudeLoginIdentity,
) -> Result<()> {
    let _installation = login_identity.installation().await;
    read_held_login(endpoint, login_identity).await.map(|_| ())
}

/// Snapshot and install project memory off the socket task. These payloads
/// are connection-only and are never journaled as conversation history.
pub(crate) async fn run_serialized_project_memory_io<T, F>(
    project_memory_io: &Arc<tokio::sync::Semaphore>,
    cancel: &CancellationToken,
    mutates_memory: bool,
    operation: F,
) -> Option<std::result::Result<Result<T>, tokio::task::JoinError>>
where
    T: Send + 'static,
    F: FnOnce() -> Result<T> + Send + 'static,
{
    let permit = tokio::select! {
        biased;
        () = cancel.cancelled() => return None,
        permit = project_memory_io.clone().acquire_owned() => {
            permit.expect("project memory I/O semaphore is never closed")
        }
    };
    // Acquiring the semaphore admits the operation. No await separates that
    // decision from starting its task. A stalled mutating write holding the
    // checkpoint barrier is the true filesystem state, not something to time out.
    let dispatch = tracing::dispatcher::get_default(Clone::clone);
    let span = tracing::Span::current();
    let mut work = mj_core::runtime::spawn_blocking(move || {
        tracing::dispatcher::with_default(&dispatch, || {
            span.in_scope(|| {
                let _permit = permit;
                operation()
            })
        })
    });
    if mutates_memory {
        Some(work.await)
    } else {
        // A disconnected reader can leave this task running, but its permit
        // and transfer state stay with it until its filesystem work finishes.
        tokio::select! {
            biased;
            () = cancel.cancelled() => {
                // Teardown need not wait for a read, but its completion still
                // has an observer that reports task failures and panics.
                mj_core::runtime::spawn(async move {
                    match work.await {
                        Ok(Ok(_)) => {}
                        Ok(Err(error)) => tracing::warn!(error = format!("{error:#}"), "cancelled project-memory read failed"),
                        Err(error) => tracing::warn!(%error, "cancelled project-memory read task stopped"),
                    }
                }.in_current_span().with_current_subscriber());
                None
            },
            result = &mut work => Some(result),
        }
    }
}

pub(super) async fn project_memory_response(
    envelope: RelayRequestEnvelope,
    endpoint: &ProjectMemoryEndpoint,
    transfer: &mut ConnectionProjectMemoryTransfer,
    session_id: &str,
    tools: mj_core::activity::ToolsInFlight,
    cancel: CancellationToken,
    mutation_guard: Option<Arc<crate::relay::RequestMutationGuard>>,
) -> Option<RelayResponseEnvelope> {
    let body = {
        let request = envelope.request.clone();
        let request_id = envelope.request_id.clone();
        let protocol_version = envelope.protocol_version;
        let mut connection_transfer = std::mem::take(transfer);
        let mutates_memory = match &request {
            RelayRequest::InstallProjectMemorySnapshot { .. }
            | RelayRequest::ReplaceProjectMemoryTree { .. } => true,
            RelayRequest::ProjectMemoryTransfer { action } => {
                crate::relay::project_memory_transfer_mutates(action)
            }
            _ => false,
        };
        #[cfg(test)]
        endpoint.io_requested.notify_one();
        #[cfg(test)]
        let io_block = endpoint.io_block.clone();
        let config = endpoint.config.clone();
        let io_span = tracing::info_span!("project_memory_io", %session_id, operation = request.method_name());
        let result =
            run_serialized_project_memory_io(&endpoint.io, &cancel, mutates_memory, move || {
                let _guard = mutation_guard;
                #[cfg(test)]
                if let Some(block) = io_block {
                    block.started.notify_one();
                    block
                        .release
                        .lock()
                        .expect("test I/O gate poisoned")
                        .recv()
                        .context("test I/O gate closed")??;
                    assert!(!block.panic_after_release, "controlled read panic");
                }
                let memory = config.read().expect("project memory config lock").clone();
                let Some(memory) = memory else {
                    return Ok((None, connection_transfer));
                };
                let result = match &request {
                    RelayRequest::ProjectMemoryTransfer { action } => {
                        apply_project_memory_transfer_request(
                            &memory,
                            &mut connection_transfer,
                            action,
                            &request_id,
                            protocol_version,
                            &tools,
                        )
                    }
                    _ => apply_project_memory_request(&memory, &request),
                };
                if let Err(error) = &result {
                    tracing::warn!(
                        error = format!("{error:#}"),
                        "project-memory request failed"
                    );
                }
                Ok((Some(result), connection_transfer))
            })
            .instrument(io_span)
            .await?;
        match result {
            Ok(Ok((result, connection_transfer))) => {
                *transfer = connection_transfer;
                match result {
                    Some(Ok(payload)) => RelayResponseBody::Ok { payload },
                    Some(Err(error)) => RelayResponseBody::Error {
                        error: RelayProtocolError {
                            code: RelayErrorCode::InvalidRequest,
                            message: format!("{error:#}"),
                            retryable: false,
                            detail: None,
                        },
                    },
                    None => RelayResponseBody::Error {
                        error: RelayProtocolError {
                            code: RelayErrorCode::InvalidState,
                            message: "this session has no project memory endpoint".into(),
                            retryable: false,
                            detail: None,
                        },
                    },
                }
            }
            Ok(Err(error)) => RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::Internal,
                    message: format!("{error:#}"),
                    retryable: true,
                    detail: None,
                },
            },
            Err(error) => RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::Internal,
                    message: format!("project memory task stopped: {error}"),
                    retryable: true,
                    detail: None,
                },
            },
        }
    };
    Some(RelayResponseEnvelope {
        request_id: envelope.request_id,
        protocol_version: envelope.protocol_version,
        body,
    })
}

#[derive(Default)]
pub(super) struct ConnectionProjectMemoryTransfer {
    next_transfer_id: u64,
    active: ActiveProjectMemoryTransfer,
    /// The turn snapshot a protocol-111 manifest described, kept so the
    /// daemon can read its file contents and the delivered tree can reuse
    /// them. It lives only on this connection; the worker's durable record
    /// stays the one authority across a reconnect.
    frozen_turn: Option<FrozenTurnMemory>,
}

/// Contents of the frozen `base` and replica trees, by digest.
struct FrozenTurnMemory {
    id: String,
    replica: ProjectMemoryReplicaIdentity,
    blobs: std::collections::HashMap<String, String>,
}

impl FrozenTurnMemory {
    /// The frozen snapshot, if it is the one `id` names and the replica it was
    /// taken from is still this connection's. A swapped replica drops it.
    fn checked(
        transfer: &mut ConnectionProjectMemoryTransfer,
        memory: &crate::worker_runtime::ProjectMemoryLaunchConfig,
        id: &str,
    ) -> Result<()> {
        let Some(frozen) = &transfer.frozen_turn else {
            anyhow::bail!("this connection has no frozen project-memory turn snapshot");
        };
        if frozen.replica != ProjectMemoryReplicaIdentity::from_config(memory) {
            transfer.frozen_turn = None;
            anyhow::bail!(
                "project-memory replica changed after snapshot started; restart the transfer"
            );
        }
        anyhow::ensure!(
            frozen.id == id,
            "project-memory handout ID does not match this connection's frozen snapshot"
        );
        Ok(())
    }
}

#[derive(Default)]
enum ActiveProjectMemoryTransfer {
    #[default]
    None,
    Download {
        transfer_id: u64,
        download: mj_core::relay::FrozenSnapshotDownload,
    },
    Upload {
        transfer_id: u64,
        kind: mj_core::relay::ProjectMemoryUploadKind,
        total_bytes: u64,
        bytes: Vec<u8>,
        /// Replica the upload was started against. Commit and append refuse
        /// to apply buffered bytes after an in-place reload swaps the endpoint.
        replica: ProjectMemoryReplicaIdentity,
    },
}

/// Identity of the project-memory replica an upload is bound to.
///
/// Other launch fields (history socket, MCP delivery, repository roots) can
/// change without making a buffered snapshot belong to a different tree.
#[derive(Clone, PartialEq, Eq)]
struct ProjectMemoryReplicaIdentity {
    project_key: String,
    root: std::path::PathBuf,
    baseline_root: std::path::PathBuf,
}

impl ProjectMemoryReplicaIdentity {
    fn from_config(memory: &crate::worker_runtime::ProjectMemoryLaunchConfig) -> Self {
        Self {
            project_key: memory.project_key.clone(),
            root: memory.root.clone(),
            baseline_root: memory.baseline_root.clone(),
        }
    }
}

impl ConnectionProjectMemoryTransfer {
    fn allocate_id(&mut self) -> Result<u64> {
        let id = self
            .next_transfer_id
            .checked_add(1)
            .context("project-memory transfer ID space exhausted for this connection")?;
        self.next_transfer_id = id;
        Ok(id)
    }
}

fn upload_replica_changed(
    active: &ActiveProjectMemoryTransfer,
    memory: &crate::worker_runtime::ProjectMemoryLaunchConfig,
) -> bool {
    match active {
        ActiveProjectMemoryTransfer::Upload { replica, .. } => {
            replica != &ProjectMemoryReplicaIdentity::from_config(memory)
        }
        ActiveProjectMemoryTransfer::Download { .. } | ActiveProjectMemoryTransfer::None => false,
    }
}

fn start_download(
    transfer: &mut ConnectionProjectMemoryTransfer,
    bytes: Vec<u8>,
) -> Result<RelayResponsePayload> {
    let total_bytes = u64::try_from(bytes.len())?;
    let transfer_id = transfer.allocate_id()?;
    transfer.active = ActiveProjectMemoryTransfer::Download {
        transfer_id,
        download: mj_core::relay::FrozenSnapshotDownload::new(bytes),
    };
    Ok(RelayResponsePayload::ProjectMemoryTransfer {
        result: mj_core::relay::ProjectMemoryTransferResult::SnapshotStarted {
            transfer_id,
            total_bytes,
        },
    })
}

fn apply_project_memory_transfer_request(
    memory: &crate::worker_runtime::ProjectMemoryLaunchConfig,
    transfer: &mut ConnectionProjectMemoryTransfer,
    action: &mj_core::relay::ProjectMemoryTransferAction,
    request_id: &str,
    protocol_version: u32,
    tools: &mj_core::activity::ToolsInFlight,
) -> Result<RelayResponsePayload> {
    use base64::Engine as _;
    use mj_core::relay::{
        ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as ResultKind,
        ProjectMemoryUploadKind as UploadKind,
    };

    match action {
        Action::BeginTurnSnapshot {
            absorbed,
            head_version,
        } => {
            anyhow::ensure!(
                matches!(&transfer.active, ActiveProjectMemoryTransfer::None),
                "this connection already owns a project-memory transfer; abort it first"
            );
            if !tools.is_empty() {
                return Ok(RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::Busy,
                });
            }
            transfer.frozen_turn = None;
            let Some((base, id, tree)) = crate::worker_runtime::project_memory::snapshot(
                memory,
                absorbed.as_deref(),
                head_version,
            )?
            else {
                return Ok(RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::InSync,
                });
            };
            let bytes = serde_json::to_vec(&mj_core::relay::ProjectMemoryTurnSnapshot {
                base: mj_core::relay::ProjectMemoryWireTree::encode(base, protocol_version)?,
                id,
                tree: mj_core::relay::ProjectMemoryWireTree::encode(tree, protocol_version)?,
            })?;
            let total_bytes = u64::try_from(bytes.len())?;
            let transfer_id = transfer.allocate_id()?;
            transfer.active = ActiveProjectMemoryTransfer::Download {
                transfer_id,
                download: mj_core::relay::FrozenSnapshotDownload::new(bytes),
            };
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::SnapshotStarted {
                    transfer_id,
                    total_bytes,
                },
            })
        }
        Action::BeginTurnManifest {
            absorbed,
            head_version,
        } => {
            anyhow::ensure!(
                matches!(&transfer.active, ActiveProjectMemoryTransfer::None),
                "this connection already owns a project-memory transfer; abort it first"
            );
            if !tools.is_empty() {
                return Ok(RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::Busy,
                });
            }
            transfer.frozen_turn = None;
            let Some((base, id, tree)) = crate::worker_runtime::project_memory::snapshot(
                memory,
                absorbed.as_deref(),
                head_version,
            )?
            else {
                return Ok(RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::InSync,
                });
            };
            let dirty = tree != base;
            let mut blobs = base.content_blobs();
            if dirty {
                blobs.extend(tree.content_blobs());
            }
            let bytes =
                mj_core::relay::encode_gzip_json(&mj_core::relay::ProjectMemoryTurnManifest {
                    id: id.clone(),
                    base: base.manifest(),
                    tree: dirty.then(|| tree.manifest()),
                })?;
            transfer.frozen_turn = Some(FrozenTurnMemory {
                id,
                replica: ProjectMemoryReplicaIdentity::from_config(memory),
                blobs,
            });
            start_download(transfer, bytes)
        }
        Action::ReadTurnBlobs { id, digests } => {
            anyhow::ensure!(
                matches!(&transfer.active, ActiveProjectMemoryTransfer::None),
                "this connection already owns a project-memory transfer; abort it first"
            );
            FrozenTurnMemory::checked(transfer, memory, id)?;
            let frozen = transfer.frozen_turn.as_ref().expect("checked above");
            let mut blobs = std::collections::BTreeMap::new();
            for digest in digests {
                mj_core::project_memory::validate_file_digest(digest)?;
                let content = frozen.blobs.get(digest).with_context(|| {
                    format!("project-memory content {digest} is not in the frozen snapshot")
                })?;
                blobs.insert(digest.clone(), content.clone());
            }
            let bytes =
                mj_core::relay::encode_gzip_json(&mj_core::relay::ProjectMemoryBlobBatch {
                    blobs,
                })?;
            start_download(transfer, bytes)
        }
        Action::BeginSnapshot => {
            anyhow::ensure!(
                matches!(&transfer.active, ActiveProjectMemoryTransfer::None),
                "this connection already owns a project-memory transfer; abort it first"
            );
            transfer.frozen_turn = None;
            let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root)
                .snapshot()?;
            let replica =
                mj_core::project_memory::ProjectMemoryStore::new(&memory.root).snapshot()?;
            let bytes = mj_core::relay::ProjectMemoryWireSnapshot::encode(
                baseline,
                replica,
                protocol_version,
            )?;
            let total_bytes = u64::try_from(bytes.len())
                .context("project-memory snapshot exceeds the transfer offset range")?;
            let transfer_id = transfer.allocate_id()?;
            transfer.active = ActiveProjectMemoryTransfer::Download {
                transfer_id,
                download: mj_core::relay::FrozenSnapshotDownload::new(bytes),
            };
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::SnapshotStarted {
                    transfer_id,
                    total_bytes,
                },
            })
        }
        Action::ReadSnapshotPage {
            transfer_id,
            offset,
        } => {
            let ActiveProjectMemoryTransfer::Download {
                transfer_id: active_id,
                download,
            } = &mut transfer.active
            else {
                anyhow::bail!("this connection has no project-memory snapshot transfer")
            };
            anyhow::ensure!(
                transfer_id == active_id,
                "project-memory snapshot transfer ID does not match this connection"
            );
            let capacity = mj_core::relay::project_memory_transfer_response_chunk_bytes(
                protocol_version,
                request_id,
            )?;
            let page = download.read(*offset, capacity)?;
            let id = *active_id;
            if page.complete {
                transfer.active = ActiveProjectMemoryTransfer::None;
            }
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::SnapshotPage {
                    transfer_id: id,
                    offset: page.offset,
                    next_offset: page.next_offset,
                    complete: page.complete,
                    chunk: page.chunk,
                },
            })
        }
        Action::BeginUpload { kind, total_bytes } => {
            anyhow::ensure!(
                matches!(&transfer.active, ActiveProjectMemoryTransfer::None),
                "this connection already owns a project-memory transfer; abort it first"
            );
            usize::try_from(*total_bytes)
                .context("project-memory upload exceeds addressable memory")?;
            if let UploadKind::DeliverDelta { id, .. } = kind {
                FrozenTurnMemory::checked(transfer, memory, id)?;
            }
            let transfer_id = transfer.allocate_id()?;
            transfer.active = ActiveProjectMemoryTransfer::Upload {
                transfer_id,
                kind: kind.clone(),
                total_bytes: *total_bytes,
                bytes: Vec::new(),
                replica: ProjectMemoryReplicaIdentity::from_config(memory),
            };
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::UploadStarted { transfer_id },
            })
        }
        Action::AppendUpload {
            transfer_id,
            offset,
            chunk,
        } => {
            if upload_replica_changed(&transfer.active, memory) {
                transfer.active = ActiveProjectMemoryTransfer::None;
                transfer.frozen_turn = None;
                anyhow::bail!(
                    "project-memory replica changed after upload started; restart the transfer"
                );
            }
            let ActiveProjectMemoryTransfer::Upload {
                transfer_id: active_id,
                total_bytes,
                bytes,
                ..
            } = &mut transfer.active
            else {
                anyhow::bail!("this connection has no project-memory upload transfer")
            };
            anyhow::ensure!(
                transfer_id == active_id,
                "project-memory upload transfer ID does not match this connection"
            );
            let expected_offset = u64::try_from(bytes.len())
                .context("project-memory upload offset exceeds the transfer range")?;
            anyhow::ensure!(
                *offset == expected_offset,
                "project-memory upload offset mismatch: expected {expected_offset}, got {offset}"
            );
            let decoded = base64::engine::general_purpose::STANDARD
                .decode(chunk)
                .context("decode project-memory upload chunk")?;
            anyhow::ensure!(!decoded.is_empty(), "project-memory upload chunk is empty");
            let new_len = bytes
                .len()
                .checked_add(decoded.len())
                .context("project-memory upload length overflow")?;
            anyhow::ensure!(
                u64::try_from(new_len)? <= *total_bytes,
                "project-memory upload exceeds its declared byte length"
            );
            bytes.extend_from_slice(&decoded);
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::UploadProgress {
                    transfer_id: *active_id,
                    next_offset: u64::try_from(new_len)?,
                },
            })
        }
        Action::CommitUpload { transfer_id } => {
            let ActiveProjectMemoryTransfer::Upload {
                transfer_id: active_id,
                kind,
                total_bytes,
                bytes,
                replica,
            } = std::mem::take(&mut transfer.active)
            else {
                anyhow::bail!("this connection has no project-memory upload transfer")
            };
            if replica != ProjectMemoryReplicaIdentity::from_config(memory) {
                transfer.frozen_turn = None;
                anyhow::bail!(
                    "project-memory replica changed after upload started; restart the transfer"
                );
            }
            if *transfer_id != active_id {
                transfer.active = ActiveProjectMemoryTransfer::Upload {
                    transfer_id: active_id,
                    kind,
                    total_bytes,
                    bytes,
                    replica,
                };
                anyhow::bail!("project-memory upload transfer ID does not match this connection");
            }
            if u64::try_from(bytes.len())? != total_bytes {
                transfer.active = ActiveProjectMemoryTransfer::Upload {
                    transfer_id: active_id,
                    kind,
                    total_bytes,
                    bytes,
                    replica,
                };
                anyhow::bail!("project-memory upload is incomplete");
            }
            if let UploadKind::DeliverDelta { id, version } = kind {
                // Whatever the outcome, this snapshot is spent: a retry starts
                // from a fresh manifest.
                let frozen = transfer.frozen_turn.take();
                let delta: mj_core::relay::ProjectMemoryDeliverDelta =
                    mj_core::relay::decode_gzip_json(&bytes)
                        .context("parse uploaded project-memory delta")?;
                let frozen =
                    frozen.context("this connection has no frozen project-memory turn snapshot")?;
                anyhow::ensure!(
                    frozen.id == id,
                    "project-memory handout ID does not match this connection's frozen snapshot"
                );
                anyhow::ensure!(
                    frozen.replica == ProjectMemoryReplicaIdentity::from_config(memory),
                    "project-memory replica changed after snapshot started; restart the transfer"
                );
                mj_core::project_memory::verify_blob_batch(&delta.blobs)?;
                let tree =
                    mj_core::project_memory::reconstruct_snapshot(&delta.manifest, |digest| {
                        frozen
                            .blobs
                            .get(digest)
                            .or_else(|| delta.blobs.get(digest))
                            .map(String::as_str)
                    })?;
                anyhow::ensure!(
                    tree.version() == version,
                    "delivered project-memory tree does not match its declared version"
                );
                let outcome = crate::worker_runtime::project_memory::deliver(
                    memory, &id, tree, version, tools,
                )?;
                return Ok(RelayResponsePayload::ProjectMemoryTransfer {
                    result: ResultKind::Delivered { outcome },
                });
            }
            let tree: mj_core::relay::ProjectMemoryWireTree =
                serde_json::from_slice(&bytes).context("parse uploaded project-memory tree")?;
            match kind {
                UploadKind::DeliverDelta { .. } => unreachable!("handled above"),
                UploadKind::Deliver { id, version } => {
                    let tree = tree.decode()?;
                    let outcome = crate::worker_runtime::project_memory::deliver(
                        memory, &id, tree, version, tools,
                    )?;
                    Ok(RelayResponsePayload::ProjectMemoryTransfer {
                        result: ResultKind::Delivered { outcome },
                    })
                }
                UploadKind::InstallSnapshot => {
                    apply_project_memory_request(
                        memory,
                        &RelayRequest::InstallProjectMemorySnapshot { snapshot: tree },
                    )?;
                    Ok(RelayResponsePayload::ProjectMemoryTransfer {
                        result: ResultKind::Installed,
                    })
                }
                UploadKind::ReplaceTree { expected_replica } => {
                    let payload = apply_project_memory_request(
                        memory,
                        &RelayRequest::ReplaceProjectMemoryTree {
                            expected_replica,
                            tree,
                        },
                    )?;
                    let RelayResponsePayload::ProjectMemoryTreeReplaced { outcome } = payload
                    else {
                        anyhow::bail!("project-memory replacement returned an unexpected result")
                    };
                    Ok(RelayResponsePayload::ProjectMemoryTransfer {
                        result: ResultKind::Replaced { outcome },
                    })
                }
            }
        }
        Action::Abort { transfer_id } => {
            let active_id = match &transfer.active {
                ActiveProjectMemoryTransfer::Download { transfer_id, .. }
                | ActiveProjectMemoryTransfer::Upload { transfer_id, .. } => *transfer_id,
                ActiveProjectMemoryTransfer::None => {
                    anyhow::bail!("this connection has no project-memory transfer to abort")
                }
            };
            anyhow::ensure!(
                *transfer_id == active_id,
                "project-memory transfer ID does not match this connection"
            );
            transfer.active = ActiveProjectMemoryTransfer::None;
            transfer.frozen_turn = None;
            Ok(RelayResponsePayload::ProjectMemoryTransfer {
                result: ResultKind::Aborted {
                    transfer_id: active_id,
                },
            })
        }
    }
}

pub(crate) fn apply_project_memory_request(
    memory: &crate::worker_runtime::ProjectMemoryLaunchConfig,
    request: &RelayRequest,
) -> Result<RelayResponsePayload> {
    let replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
    let baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
    match request {
        RelayRequest::ProjectMemorySnapshot => Ok(RelayResponsePayload::ProjectMemorySnapshot {
            baseline: mj_core::relay::ProjectMemoryWireTree::encode(
                baseline.snapshot()?,
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            )?,
            replica: mj_core::relay::ProjectMemoryWireTree::encode(
                replica.snapshot()?,
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            )?,
        }),
        RelayRequest::InstallProjectMemorySnapshot { snapshot } => {
            let snapshot = snapshot.clone().decode()?;
            replica.install_snapshot(&snapshot)?;
            baseline.install_snapshot(&snapshot)?;
            Ok(RelayResponsePayload::ProjectMemorySnapshotInstalled)
        }
        RelayRequest::ReplaceProjectMemoryTree {
            expected_replica,
            tree,
        } => {
            let current_replica = replica.snapshot()?;
            if current_replica.version() != *expected_replica {
                return Ok(RelayResponsePayload::ProjectMemoryTreeReplaced {
                    outcome: mj_core::project_memory::ReplicaReplaceOutcome::ReplicaChanged,
                });
            }
            let tree = tree.clone().decode()?;
            replica.replace_tree(&tree)?;
            baseline.replace_tree(&tree)?;
            Ok(RelayResponsePayload::ProjectMemoryTreeReplaced {
                outcome: mj_core::project_memory::ReplicaReplaceOutcome::Replaced,
            })
        }
        other => bail!("{} is not a project memory request", other.method_name()),
    }
}

#[cfg(all(test, unix))]
pub(crate) fn apply_credential_request(
    endpoint: &CredentialEndpoint,
    request: &RelayRequest,
) -> Result<RelayResponsePayload> {
    apply_credential_request_at(endpoint, &endpoint.home.join("github-token"), request)
}

pub(crate) fn apply_credential_request_at(
    endpoint: &CredentialEndpoint,
    github_token_path: &std::path::Path,
    request: &RelayRequest,
) -> Result<RelayResponsePayload> {
    use base64::Engine as _;
    use base64::engine::general_purpose::STANDARD as BASE64;
    use mj_core::credentials::{
        CredentialSnapshot, MAX_CREDENTIAL_BYTES, MAX_GITHUB_TOKEN_BYTES, read_credential_file,
        read_github_token, remove_github_token, write_credential_file, write_github_token,
    };
    use mj_core::skills::{
        MAX_SKILLS_ARCHIVE_BYTES, SkillsArchive, collect_skills, install_skills,
    };

    let slopcop_login_path = endpoint.home.join(mj_core::slopcop::LOGIN_FILE);
    match request {
        RelayRequest::AwsCredentialsState => Ok(credential_state_payload(
            &mj_core::aws_credentials::state(&endpoint.home)?,
        )),
        RelayRequest::AwsCredentialsScope => Ok(RelayResponsePayload::AwsCredentialsScope {
            scope: mj_core::aws_credentials::scope(&endpoint.home)?,
            profile: mj_core::aws_credentials::staged_profile(&endpoint.home)?,
        }),
        RelayRequest::RemoveAwsCredentials => Ok(credential_state_payload(
            &mj_core::aws_credentials::remove(&endpoint.home)?,
        )),
        RelayRequest::SlopcopLoginState => Ok(credential_state_payload(
            &mj_core::slopcop::read_login(&slopcop_login_path)?.0,
        )),
        RelayRequest::InstallSlopcopLogin { data } => {
            if data.len() > mj_core::slopcop::MAX_LOGIN_BYTES * 2 {
                bail!(
                    "slopcop login is above the {} byte limit",
                    mj_core::slopcop::MAX_LOGIN_BYTES
                );
            }
            let bytes = BASE64
                .decode(data.as_bytes())
                .context("decode slopcop login payload")?;
            Ok(credential_state_payload(&mj_core::slopcop::write_login(
                &slopcop_login_path,
                &bytes,
            )?))
        }
        RelayRequest::RemoveSlopcopLogin => {
            mj_core::slopcop::remove_login(&slopcop_login_path)?;
            Ok(credential_state_payload(
                &mj_core::credentials::CredentialSnapshot::absent(),
            ))
        }
        RelayRequest::InstallAwsCredentials { data, scope } => {
            if data.len() > MAX_CREDENTIAL_BYTES * 2 {
                bail!("AWS credential payload is above the {MAX_CREDENTIAL_BYTES} byte limit");
            }
            let bytes = BASE64
                .decode(data.as_bytes())
                .context("decode AWS credential payload")?;
            let credentials =
                mj_core::aws_credentials::AwsCredentials::decode(&bytes)?.with_scope(scope.clone());
            Ok(credential_state_payload(
                &credentials.install(&endpoint.home, &endpoint.home)?,
            ))
        }
        RelayRequest::CredentialState => {
            let (snapshot, _) = read_credential_file(endpoint.harness, &endpoint.marker)?;
            Ok(credential_state_payload(&snapshot))
        }
        RelayRequest::ReadCredentials => {
            let (snapshot, bytes) = read_credential_file(endpoint.harness, &endpoint.marker)?;
            if !snapshot.present {
                bail!("session has no {} credentials", endpoint.marker.display());
            }
            Ok(RelayResponsePayload::Credentials {
                data: BASE64.encode(&bytes),
            })
        }
        RelayRequest::InstallCredentials { data } => {
            if !endpoint.harness.keeps_logins_in_database() {
                bail!("file credential installs must use the async destination-owned install path");
            }
            if data.len() > MAX_CREDENTIAL_BYTES * 2 {
                bail!("credential payload is above the {MAX_CREDENTIAL_BYTES} byte limit");
            }
            let bytes = BASE64
                .decode(data.as_bytes())
                .context("decode credential payload")?;
            write_credential_file(endpoint.harness, &endpoint.marker, &bytes)?;
            Ok(credential_state_payload(&CredentialSnapshot::of(
                endpoint.harness,
                &bytes,
            )))
        }
        RelayRequest::SkillsState => {
            let archive = collect_skills(endpoint.harness, &endpoint.home)?;
            Ok(skills_state_payload(&archive.state()))
        }
        RelayRequest::InstallSkills { data } => {
            // Base64 inflates by a third; rejecting early keeps a hostile
            // controller from making the worker buffer an endless frame.
            if data.len() > MAX_SKILLS_ARCHIVE_BYTES * 2 {
                bail!("skills payload is above the {MAX_SKILLS_ARCHIVE_BYTES} byte archive limit");
            }
            let bytes = BASE64
                .decode(data.as_bytes())
                .context("decode skills payload")?;
            let archive = SkillsArchive::decode(&bytes)?;
            install_skills(endpoint.harness, &endpoint.home, &archive)?;
            let installed = collect_skills(endpoint.harness, &endpoint.home)?;
            Ok(skills_state_payload(&installed.state()))
        }
        RelayRequest::GithubTokenState => {
            let (snapshot, _) = read_github_token(github_token_path)?;
            Ok(github_token_state_payload(&snapshot))
        }
        RelayRequest::InstallGithubToken { data } => {
            anyhow::ensure!(
                !endpoint.no_github_credentials,
                "GitHub credentials are disabled for this session"
            );
            if data.len() > MAX_GITHUB_TOKEN_BYTES * 2 {
                bail!("GitHub token is above the {MAX_GITHUB_TOKEN_BYTES} byte limit");
            }
            let bytes = BASE64
                .decode(data.as_bytes())
                .context("decode GitHub token payload")?;
            let snapshot = write_github_token(github_token_path, &bytes)?;
            Ok(github_token_state_payload(&snapshot))
        }
        RelayRequest::RemoveGithubToken => {
            remove_github_token(github_token_path)?;
            Ok(github_token_state_payload(
                &mj_core::credentials::GithubTokenSnapshot::absent(),
            ))
        }
        other => bail!(
            "{} is not a credential, GitHub token, or skills request",
            other.method_name()
        ),
    }
}

pub(crate) fn skills_state_payload(
    state: &mj_core::skills::SkillsSyncState,
) -> RelayResponsePayload {
    RelayResponsePayload::SkillsState {
        present: state.present,
        fingerprint: state.fingerprint.clone(),
    }
}

pub(crate) fn credential_state_payload(
    snapshot: &mj_core::credentials::CredentialSnapshot,
) -> RelayResponsePayload {
    RelayResponsePayload::CredentialState {
        present: snapshot.present,
        fingerprint: snapshot.fingerprint.clone(),
        freshness_epoch_ms: snapshot.freshness_epoch_ms,
    }
}

pub(crate) fn github_token_state_payload(
    snapshot: &mj_core::credentials::GithubTokenSnapshot,
) -> RelayResponsePayload {
    RelayResponsePayload::GithubTokenState {
        present: snapshot.present,
        fingerprint: snapshot.fingerprint.clone(),
    }
}

pub(crate) async fn write_response(
    writer: &mut (impl tokio::io::AsyncWrite + Unpin),
    response: &RelayResponseEnvelope,
) -> Result<()> {
    let encoded = encode_response(response)?;
    writer.write_all(&encoded).await?;
    writer.flush().await?;
    Ok(())
}

fn encode_response(response: &RelayResponseEnvelope) -> Result<Vec<u8>> {
    let mut encoded = serde_json::to_vec(response)?;
    if encoded.len().saturating_add(1) > mj_core::relay::MAX_FRAME_BYTES {
        bail!("relay response frame is too large");
    }
    encoded.push(b'\n');
    Ok(encoded)
}

/// Protocol rejections are ordinary responses rather than Rust errors, so
/// the socket loop must log them explicitly. Keep this next to the write
/// boundary so every request route (including credentials and old
/// protocol methods) gets the same session and operation context.
pub(crate) async fn write_logged_response(
    writer: &mut mj_core::local_sockets::LocalWriteHalf,
    response: &RelayResponseEnvelope,
    session_id: &str,
    operation: &str,
) -> Result<()> {
    log_response_error(response, session_id, operation);
    write_response(writer, response).await
}

pub(crate) fn try_write_logged_response(
    writer: &mj_core::local_sockets::LocalWriteHalf,
    response: &RelayResponseEnvelope,
    session_id: &str,
    operation: &str,
) -> Result<bool> {
    log_response_error(response, session_id, operation);
    let encoded = encode_response(response)?;
    let mut written = 0;
    while written < encoded.len() {
        match writer.try_write(&encoded[written..]) {
            Ok(0) => bail!("peer closed relay connection before accepting {operation} reply"),
            Ok(count) => written += count,
            Err(error) if error.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                tracing::warn!(%session_id, %operation, request_id = %response.request_id,
                    written, total = encoded.len(), "relay reply blocked by peer");
                return Ok(false);
            }
            Err(error) => return Err(error.into()),
        }
    }
    Ok(true)
}

fn log_response_error(response: &RelayResponseEnvelope, session_id: &str, operation: &str) {
    if let RelayResponseBody::Error { error } = &response.body {
        tracing::warn!(
            %session_id,
            %operation,
            request_id = %response.request_id,
            protocol_version = response.protocol_version,
            relay_error_code = ?error.code,
            relay_retryable = error.retryable,
            error_message = %error.message,
            "relay request returned an error"
        );
    }
}

fn internal_relay_error(error: anyhow::Error) -> RelayProtocolError {
    RelayProtocolError {
        code: RelayErrorCode::Internal,
        message: format!("{error:#}"),
        retryable: true,
        detail: None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn stop_background_task_rolls_back_claude_ack_when_cut_replay_fails() {
        let root = tempfile::tempdir().unwrap();
        let mut durable =
            DurableRelay::open(root.path(), "018f9dd2-a3b4-7c8d-9000-123456789abc", "1.0.0")
                .unwrap();
        durable.set_harness_turn_policy(crate::relay::HarnessTurnPolicy::ClaudeAdapter);
        durable.set_background_work_policy(crate::relay::BackgroundWorkPolicy::AirTasks);
        durable
            .air_task_changed(
                "root".into(),
                crate::acp::AirTaskUpdate::Spawned {
                    task_id: "sleeper".into(),
                    description: "sleeper".into(),
                    can_stop: true,
                },
            )
            .unwrap();
        crate::relay::test_support::ready_checkpoint(&mut durable, "barrier-1");
        durable
            .record_observation(RelayObservation::Warning {
                message: "held".into(),
            })
            .unwrap();
        durable.inject_commit_write_fault();
        let relay = Arc::new(RelayCell::new(durable));
        let (commands, mut received) = mpsc::channel(1);
        let answer = background_task_stop_response(
            crate::relay::test_support::relay_request(
                "stop",
                RelayRequest::StopBackgroundTask {
                    background_task_id: "air:4:root:sleeper".into(),
                },
            ),
            Some(&commands),
            &relay,
        )
        .await;
        let RelayResponseBody::Error { error } = answer.body else {
            panic!("failed replay must reject the stop");
        };
        assert!(
            error.message.contains("injected write failure"),
            "{error:?}"
        );
        assert!(received.try_recv().is_err());
        assert!(
            !relay
                .write(|state| crate::relay::test_support::consume_test_claude_stop(state, "root"))
                .await
        );
    }

    // Hard-won: 1e7e59c0d: snapshot recovery could overwrite a foreground tool's edit.
    #[test]
    fn busy_turn_snapshot_does_not_finish_pending_incoming() {
        use mj_core::relay::{
            ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
        };
        let temp = tempfile::tempdir().unwrap();
        let memory = crate::worker_runtime::ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        std::fs::create_dir_all(&memory.root).unwrap();
        std::fs::create_dir_all(&memory.baseline_root).unwrap();
        std::fs::write(memory.root.join("note.md"), "original").unwrap();
        let old = serde_json::json!({"files": {"/note.md": "original"}});
        let incoming = serde_json::json!({"files": {"/note.md": "incoming"}});
        let record = serde_json::json!({"base": old, "base_version": null, "handout": {"id": "id", "tree": old}, "incoming": incoming});
        let record_path = memory.baseline_root.join(".hel-memory-record.json");
        let bytes = serde_json::to_vec(&record).unwrap();
        std::fs::write(&record_path, &bytes).unwrap();
        let tools = mj_core::activity::ToolsInFlight::default();
        let call: agent_client_protocol::v1::schema::SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
        tools.observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
        let mut transfer = ConnectionProjectMemoryTransfer::default();
        let action = Action::BeginTurnSnapshot {
            absorbed: None,
            head_version: mj_core::project_memory::ProjectMemorySnapshot::default().version(),
        };
        let result = apply_project_memory_transfer_request(
            &memory,
            &mut transfer,
            &action,
            "request",
            mj_core::relay::RELAY_PROTOCOL_VERSION,
            &tools,
        )
        .unwrap();
        assert!(matches!(
            result,
            RelayResponsePayload::ProjectMemoryTransfer {
                result: Reply::Busy
            }
        ));
        assert_eq!(std::fs::read(&record_path).unwrap(), bytes);
        assert_eq!(
            std::fs::read_to_string(memory.root.join("note.md")).unwrap(),
            "original"
        );
        tools.retire_owner(&mj_core::activity::ForegroundOwner::Unowned);
        let result = apply_project_memory_transfer_request(
            &memory,
            &mut transfer,
            &action,
            "request",
            mj_core::relay::RELAY_PROTOCOL_VERSION,
            &tools,
        )
        .unwrap();
        assert!(matches!(
            result,
            RelayResponsePayload::ProjectMemoryTransfer {
                result: Reply::SnapshotStarted { .. }
            }
        ));
        assert_eq!(
            std::fs::read_to_string(memory.root.join("note.md")).unwrap(),
            "incoming"
        );
    }

    // Hard-won: an InstallSnapshot upload started before an in-place reload
    // must not commit onto the replacement replica or its baseline.
    #[test]
    fn install_snapshot_upload_refuses_commit_after_replica_reload() {
        use base64::Engine as _;
        use mj_core::relay::{
            ProjectMemoryTransferAction as Action, ProjectMemoryUploadKind as UploadKind,
        };

        let temp = tempfile::tempdir().unwrap();
        let mut memory = crate::worker_runtime::ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("old-replica"),
            baseline_root: temp.path().join("old-baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let old_replica = mj_core::project_memory::ProjectMemoryStore::new(&memory.root);
        let old_baseline = mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root);
        let old_tree = mj_core::project_memory::ProjectMemorySnapshot {
            files: std::collections::BTreeMap::from([("/MEMORY.md".into(), "old replica".into())]),
        };
        old_replica.install_snapshot(&old_tree).unwrap();
        old_baseline.install_snapshot(&old_tree).unwrap();

        let replacement = mj_core::project_memory::ProjectMemorySnapshot {
            files: std::collections::BTreeMap::from([(
                "/MEMORY.md".into(),
                "must not land".into(),
            )]),
        };
        let bytes = serde_json::to_vec(
            &mj_core::relay::ProjectMemoryWireTree::encode(
                replacement,
                mj_core::relay::RELAY_PROTOCOL_VERSION,
            )
            .unwrap(),
        )
        .unwrap();
        let tools = mj_core::activity::ToolsInFlight::default();
        let mut transfer = ConnectionProjectMemoryTransfer::default();
        let started = apply_project_memory_transfer_request(
            &memory,
            &mut transfer,
            &Action::BeginUpload {
                kind: UploadKind::InstallSnapshot,
                total_bytes: u64::try_from(bytes.len()).unwrap(),
            },
            "begin",
            mj_core::relay::RELAY_PROTOCOL_VERSION,
            &tools,
        )
        .unwrap();
        let RelayResponsePayload::ProjectMemoryTransfer {
            result: mj_core::relay::ProjectMemoryTransferResult::UploadStarted { transfer_id },
        } = started
        else {
            panic!("upload did not start: {started:?}");
        };
        apply_project_memory_transfer_request(
            &memory,
            &mut transfer,
            &Action::AppendUpload {
                transfer_id,
                offset: 0,
                chunk: base64::engine::general_purpose::STANDARD.encode(&bytes),
            },
            "append",
            mj_core::relay::RELAY_PROTOCOL_VERSION,
            &tools,
        )
        .unwrap();

        let new_root = temp.path().join("new-replica");
        let new_baseline_root = temp.path().join("new-baseline");
        let new_tree = mj_core::project_memory::ProjectMemorySnapshot {
            files: std::collections::BTreeMap::from([("/MEMORY.md".into(), "new replica".into())]),
        };
        let new_baseline_tree = mj_core::project_memory::ProjectMemorySnapshot {
            files: std::collections::BTreeMap::from([("/MEMORY.md".into(), "new baseline".into())]),
        };
        mj_core::project_memory::ProjectMemoryStore::new(&new_root)
            .install_snapshot(&new_tree)
            .unwrap();
        mj_core::project_memory::ProjectMemoryStore::new(&new_baseline_root)
            .install_snapshot(&new_baseline_tree)
            .unwrap();
        memory.root = new_root;
        memory.baseline_root = new_baseline_root;
        memory.project_key = "reloaded".into();

        let error = apply_project_memory_transfer_request(
            &memory,
            &mut transfer,
            &Action::CommitUpload { transfer_id },
            "commit",
            mj_core::relay::RELAY_PROTOCOL_VERSION,
            &tools,
        )
        .unwrap_err();
        assert!(
            error
                .to_string()
                .contains("project-memory replica changed after upload started"),
            "{error:#}"
        );
        assert!(matches!(transfer.active, ActiveProjectMemoryTransfer::None));
        assert_eq!(
            mj_core::project_memory::ProjectMemoryStore::new(&memory.root)
                .snapshot()
                .unwrap(),
            new_tree
        );
        assert_eq!(
            mj_core::project_memory::ProjectMemoryStore::new(&memory.baseline_root)
                .snapshot()
                .unwrap(),
            new_baseline_tree
        );
        assert_eq!(old_replica.snapshot().unwrap(), old_tree);
        assert_eq!(old_baseline.snapshot().unwrap(), old_tree);
    }

    fn codex_login(refreshed: &str) -> Vec<u8> {
        serde_json::to_vec(&serde_json::json!({
            "auth_mode": "chatgpt",
            "tokens": {"access_token": format!("access-{refreshed}")},
            "last_refresh": refreshed,
        }))
        .unwrap()
    }

    // Hard-won: #1485: an install used bytes captured before waiting for the harness refresh lock.
    #[tokio::test]
    async fn credential_install_reports_the_newer_file_found_after_waiting_for_native_lock() {
        use base64::Engine as _;

        let home = tempfile::tempdir().unwrap();
        let marker = home.path().join("auth.json");
        let initial = codex_login("2026-09-25T20:00:00Z");
        let incoming = codex_login("2026-09-25T21:00:00Z");
        let latest = codex_login("2026-09-25T22:00:00Z");
        std::fs::write(&marker, &initial).unwrap();
        let held = mj_core::credentials::CredentialWriteGuard::acquire(
            mj_core::config::HarnessKind::Codex,
            &marker,
        )
        .await
        .unwrap();
        let endpoint = CredentialEndpoint {
            no_github_credentials: false,
            harness: mj_core::config::HarnessKind::Codex,
            home: home.path().to_owned(),
            marker: marker.clone(),
        };
        let data = base64::engine::general_purpose::STANDARD.encode(incoming);
        let relay_root = tempfile::tempdir().unwrap();
        let relay =
            crate::relay::DurableRelay::open(relay_root.path(), "credential-lock-race", "fixture")
                .unwrap();
        let identity = relay.login_identity.clone();
        identity.observe_file(Some(mj_core::credentials::credential_fingerprint(&initial)));
        let worker_identity = identity.clone();
        let mut install = mj_core::runtime::spawn(async move {
            credential_response(
                RelayRequestEnvelope {
                    request_id: "credential-lock-race".into(),
                    protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                    request: RelayRequest::InstallCredentials { data },
                },
                &Ok(endpoint.clone()),
                &endpoint.home,
                &worker_identity,
            )
            .await
        });
        assert!(
            tokio::time::timeout(std::time::Duration::from_millis(200), &mut install)
                .await
                .is_err(),
            "install must wait for the held destination lock"
        );
        std::fs::write(&marker, &latest).unwrap();
        drop(held);

        let response = install.await.unwrap();
        let RelayResponseBody::Ok {
            payload:
                RelayResponsePayload::CredentialState {
                    fingerprint,
                    present,
                    ..
                },
        } = response.body
        else {
            panic!("unexpected credential install response: {response:?}");
        };
        assert!(present);
        assert_eq!(
            fingerprint,
            mj_core::credentials::credential_fingerprint(&latest)
        );
        assert_eq!(
            relay.operational_state().held_login_fingerprint.as_deref(),
            Some(fingerprint.as_str())
        );
        assert_eq!(std::fs::read(marker).unwrap(), latest);
    }

    use base64::Engine as _;
    use base64::engine::general_purpose::STANDARD as BASE64;

    /// Drives the worker's transfer handler directly, as one relay connection.
    struct DeltaConnection {
        memory: crate::worker_runtime::ProjectMemoryLaunchConfig,
        transfer: ConnectionProjectMemoryTransfer,
        tools: mj_core::activity::ToolsInFlight,
    }

    const REQUEST_ID: &str = "relay-ffffffffffffffff-18446744073709551615";

    impl DeltaConnection {
        fn new(
            directory: &std::path::Path,
            tree: &mj_core::project_memory::ProjectMemorySnapshot,
        ) -> Self {
            let memory = crate::worker_runtime::ProjectMemoryLaunchConfig {
                project_key: "test".into(),
                root: directory.join("replica"),
                baseline_root: directory.join("baseline"),
                repository_roots: Default::default(),
                mcp_delivery: Default::default(),
                history_socket: None,
            };
            mj_core::project_memory::render_memory_tree(&memory.baseline_root, tree, false)
                .unwrap();
            mj_core::project_memory::render_memory_tree(&memory.root, tree, false).unwrap();
            Self {
                memory,
                transfer: ConnectionProjectMemoryTransfer::default(),
                tools: Default::default(),
            }
        }

        fn step(
            &mut self,
            action: mj_core::relay::ProjectMemoryTransferAction,
        ) -> Result<mj_core::relay::ProjectMemoryTransferResult> {
            match apply_project_memory_transfer_request(
                &self.memory,
                &mut self.transfer,
                &action,
                REQUEST_ID,
                mj_core::relay::RELAY_PROTOCOL_VERSION,
                &self.tools,
            )? {
                RelayResponsePayload::ProjectMemoryTransfer { result } => Ok(result),
                other => panic!("unexpected payload {other:?}"),
            }
        }

        /// Read every page of the download `started` announced.
        fn download(
            &mut self,
            started: mj_core::relay::ProjectMemoryTransferResult,
        ) -> (Vec<u8>, usize) {
            use mj_core::relay::{
                ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
            };
            let Reply::SnapshotStarted {
                transfer_id,
                total_bytes,
            } = started
            else {
                panic!("no download started: {started:?}");
            };
            let (mut bytes, mut pages) = (Vec::new(), 0);
            loop {
                let Reply::SnapshotPage {
                    next_offset,
                    complete,
                    chunk,
                    ..
                } = self
                    .step(Action::ReadSnapshotPage {
                        transfer_id,
                        offset: bytes.len() as u64,
                    })
                    .unwrap()
                else {
                    panic!("not a page");
                };
                bytes.extend(BASE64.decode(chunk).unwrap());
                pages += 1;
                assert_eq!(next_offset, bytes.len() as u64);
                if complete {
                    assert_eq!(total_bytes, bytes.len() as u64);
                    return (bytes, pages);
                }
            }
        }

        fn manifest(
            &mut self,
            head: &mj_core::project_memory::ProjectMemorySnapshot,
        ) -> Option<mj_core::relay::ProjectMemoryTurnManifest> {
            use mj_core::relay::{
                ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
            };
            let started = self
                .step(Action::BeginTurnManifest {
                    absorbed: None,
                    head_version: head.version(),
                })
                .unwrap();
            match started {
                Reply::InSync => None,
                started => {
                    let (bytes, _) = self.download(started);
                    Some(mj_core::relay::decode_gzip_json(&bytes).unwrap())
                }
            }
        }

        fn blobs(
            &mut self,
            id: &str,
            digests: &[String],
        ) -> Result<(std::collections::BTreeMap<String, String>, usize)> {
            use mj_core::relay::ProjectMemoryTransferAction as Action;
            let started = self.step(Action::ReadTurnBlobs {
                id: id.into(),
                digests: digests.to_vec(),
            })?;
            let (bytes, pages) = self.download(started);
            let batch: mj_core::relay::ProjectMemoryBlobBatch =
                mj_core::relay::decode_gzip_json(&bytes).unwrap();
            Ok((batch.blobs, pages))
        }

        fn deliver_delta(
            &mut self,
            id: &str,
            version: mj_core::project_memory::TreeVersion,
            delta: &mj_core::relay::ProjectMemoryDeliverDelta,
        ) -> Result<mj_core::relay::ProjectMemoryTransferResult> {
            use mj_core::relay::{
                ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
                ProjectMemoryUploadKind as UploadKind,
            };
            let bytes = mj_core::relay::encode_gzip_json(delta).unwrap();
            let Reply::UploadStarted { transfer_id } = self.step(Action::BeginUpload {
                kind: UploadKind::DeliverDelta {
                    id: id.into(),
                    version,
                },
                total_bytes: bytes.len() as u64,
            })?
            else {
                panic!("upload did not start");
            };
            let capacity = mj_core::relay::project_memory_transfer_request_chunk_bytes(
                mj_core::relay::RELAY_PROTOCOL_VERSION,
                REQUEST_ID,
            )
            .unwrap();
            let mut offset = 0;
            for chunk in bytes.chunks(capacity) {
                self.step(Action::AppendUpload {
                    transfer_id,
                    offset,
                    chunk: BASE64.encode(chunk),
                })?;
                offset += chunk.len() as u64;
            }
            self.step(Action::CommitUpload { transfer_id })
        }

        fn replica(&self) -> mj_core::project_memory::ProjectMemorySnapshot {
            mj_core::project_memory::ProjectMemoryStore::new(&self.memory.root)
                .snapshot()
                .unwrap()
        }
    }

    fn incompressible(length: usize) -> String {
        let mut state = 0x9e37_79b9_7f4a_7c15_u64;
        (0..length)
            .map(|_| {
                state ^= state << 13;
                state ^= state >> 7;
                state ^= state << 17;
                char::from(b'!' + (state % 90) as u8)
            })
            .collect()
    }

    fn memory_tree(files: &[(&str, String)]) -> mj_core::project_memory::ProjectMemorySnapshot {
        mj_core::project_memory::ProjectMemorySnapshot {
            files: files
                .iter()
                .map(|(path, text)| (path.to_string(), text.clone()))
                .collect(),
        }
    }

    fn delivered(result: mj_core::relay::ProjectMemoryTransferResult) -> bool {
        matches!(
            result,
            mj_core::relay::ProjectMemoryTransferResult::Delivered {
                outcome: mj_core::relay::ProjectMemoryDeliveryOutcome::Delivered
            }
        )
    }

    #[test]
    fn turn_manifest_serves_only_its_frozen_snapshot_across_pages_and_busy_probes() {
        use mj_core::project_memory::file_content_digest;
        use mj_core::relay::{
            ProjectMemoryTransferAction as Action, ProjectMemoryTransferResult as Reply,
        };
        let temp = tempfile::tempdir().unwrap();
        let big = incompressible(10 * 1024 * 1024);
        let base = memory_tree(&[
            ("/a.md", "alpha\n".repeat(20_000)),
            ("/b.md", "bravo\n".into()),
            ("/big.md", big.clone()),
        ]);
        let mut worker = DeltaConnection::new(temp.path(), &base);
        let head = memory_tree(&[("/other.md", "canonical moved\n".into())]);

        // Nothing frozen yet.
        assert!(worker.blobs("any", &[file_content_digest("x")]).is_err());

        // A local edit and an addition make the replica differ from `base`.
        std::fs::write(
            worker.memory.root.join("a.md"),
            "alpha local\n".repeat(20_000),
        )
        .unwrap();
        std::fs::write(worker.memory.root.join("new.md"), "new\n").unwrap();
        let local = memory_tree(&[
            ("/a.md", "alpha local\n".repeat(20_000)),
            ("/b.md", "bravo\n".into()),
            ("/big.md", big.clone()),
            ("/new.md", "new\n".into()),
        ]);
        let manifest = worker.manifest(&head).expect("the worker is behind head");
        assert_eq!(manifest.base, base.manifest());
        assert_eq!(manifest.tree, Some(local.manifest()));

        // A busy probe is refused and keeps the frozen snapshot usable.
        let call: agent_client_protocol::v1::schema::SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
        worker
            .tools
            .observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
        assert!(matches!(
            worker
                .step(Action::BeginTurnManifest {
                    absorbed: None,
                    head_version: head.version()
                })
                .unwrap(),
            Reply::Busy
        ));
        worker
            .tools
            .retire_owner(&mj_core::activity::ForegroundOwner::Unowned);

        // Only the frozen contents are served, by exact digest, and a page
        // sequence larger than one relay frame reassembles.
        let edited = file_content_digest(&local.files["/a.md"]);
        let (blobs, pages) = worker
            .blobs(&manifest.id, std::slice::from_ref(&edited))
            .unwrap();
        assert_eq!(blobs[&edited], local.files["/a.md"]);
        assert!(pages >= 1);
        let big_digest = file_content_digest(&big);
        let (blobs, pages) = worker
            .blobs(&manifest.id, &[big_digest.clone(), big_digest.clone()])
            .unwrap();
        assert_eq!(blobs.len(), 1, "repeated digests are served once");
        assert_eq!(blobs[&big_digest], big);
        assert!(
            pages > 1,
            "a 10 MiB blob must span relay frames, got {pages}"
        );
        assert!(
            worker
                .blobs(&manifest.id, &[file_content_digest("never seen")])
                .is_err()
        );
        assert!(
            worker
                .blobs(&manifest.id, &["not-a-digest".into()])
                .is_err()
        );
        assert!(worker.blobs("another-handout", &[edited]).is_err());

        // Abort drops the snapshot.
        let started = worker
            .step(Action::ReadTurnBlobs {
                id: manifest.id.clone(),
                digests: vec![file_content_digest(&big)],
            })
            .unwrap();
        let Reply::SnapshotStarted { transfer_id, .. } = started else {
            panic!("no download");
        };
        worker.step(Action::Abort { transfer_id }).unwrap();
        assert!(
            worker
                .blobs(&manifest.id, &[file_content_digest(&big)])
                .is_err()
        );
    }

    #[test]
    fn a_pure_pull_sends_one_manifest_and_applies_a_delta_that_reuses_frozen_contents() {
        use mj_core::project_memory::file_content_digest;
        let temp = tempfile::tempdir().unwrap();
        let base = memory_tree(&[
            ("/a.md", "alpha\n".repeat(20_000)),
            ("/b.md", "bravo\n".into()),
            ("/gone.md", "gone\n".into()),
        ]);
        let mut worker = DeltaConnection::new(temp.path(), &base);
        // Canonical changed one file, deleted another and added one.
        let merged = memory_tree(&[
            ("/a.md", "alpha\n".repeat(20_000)),
            ("/b.md", "bravo changed elsewhere\n".into()),
            ("/added.md", "added elsewhere\n".into()),
        ]);

        let manifest = worker.manifest(&merged).unwrap();
        assert_eq!(manifest.tree, None, "no local edit: one manifest");
        assert_eq!(manifest.base, base.manifest());

        // The delta carries only contents the worker does not already hold.
        let known = base.content_blobs();
        let blobs = merged
            .files
            .values()
            .filter(|text| !known.contains_key(&file_content_digest(text)))
            .map(|text| (file_content_digest(text), text.clone()))
            .collect::<std::collections::BTreeMap<_, _>>();
        assert_eq!(blobs.len(), 2);
        let delta = mj_core::relay::ProjectMemoryDeliverDelta {
            manifest: merged.manifest(),
            blobs,
        };
        assert!(delivered(
            worker
                .deliver_delta(&manifest.id, merged.version(), &delta)
                .unwrap()
        ));
        assert_eq!(worker.replica(), merged);

        // The spent snapshot cannot serve contents again, and the worker is
        // now in sync with the head it was delivered.
        assert!(
            worker
                .blobs(&manifest.id, &[file_content_digest("bravo\n")])
                .is_err()
        );
        assert!(worker.manifest(&merged).is_none());
    }

    #[test]
    fn a_delta_that_does_not_verify_is_refused_without_touching_the_replica() {
        use mj_core::project_memory::file_content_digest;
        let temp = tempfile::tempdir().unwrap();
        let base = memory_tree(&[("/a.md", "alpha\n".into()), ("/b.md", "bravo\n".into())]);
        let head = memory_tree(&[
            ("/a.md", "alpha elsewhere\n".into()),
            ("/b.md", "bravo\n".into()),
        ]);
        let merged = head.clone();
        let blob = |text: &str| (file_content_digest(text), text.to_owned());
        let honest = mj_core::relay::ProjectMemoryDeliverDelta {
            manifest: merged.manifest(),
            blobs: [blob("alpha elsewhere\n")].into(),
        };
        let before = |worker: &DeltaConnection| {
            (
                worker.replica(),
                mj_core::project_memory::ProjectMemoryStore::new(&worker.memory.baseline_root)
                    .snapshot()
                    .unwrap(),
            )
        };
        let mut worker = DeltaConnection::new(temp.path(), &base);
        let untouched = before(&worker);

        for (name, delta, version) in [
            (
                "a blob that does not match its digest",
                mj_core::relay::ProjectMemoryDeliverDelta {
                    blobs: [(
                        file_content_digest("alpha elsewhere\n"),
                        "tampered\n".into(),
                    )]
                    .into(),
                    ..honest.clone()
                },
                merged.version(),
            ),
            (
                "a manifest digest nobody supplied",
                mj_core::relay::ProjectMemoryDeliverDelta {
                    blobs: Default::default(),
                    ..honest.clone()
                },
                merged.version(),
            ),
            (
                "a path that escapes the memory tree",
                mj_core::relay::ProjectMemoryDeliverDelta {
                    manifest: [(
                        "/../escape.md".to_owned(),
                        file_content_digest("alpha elsewhere\n"),
                    )]
                    .into(),
                    ..honest.clone()
                },
                merged.version(),
            ),
            (
                "a declared version the tree does not have",
                honest.clone(),
                mj_core::project_memory::TreeVersion("0".repeat(64)),
            ),
        ] {
            let manifest = worker.manifest(&head).unwrap();
            worker
                .deliver_delta(&manifest.id, version, &delta)
                .expect_err(name);
            assert_eq!(before(&worker), untouched, "{name} changed the worker");
            // The snapshot is spent: a retry starts from a fresh manifest.
            assert!(
                worker
                    .blobs(&manifest.id, &[file_content_digest("alpha\n")])
                    .is_err()
            );
        }

        // A handout from another snapshot is refused before any bytes move.
        worker.manifest(&head).unwrap();
        worker
            .deliver_delta("someone-else", merged.version(), &honest)
            .expect_err("handout mismatch");

        // The same delta is accepted once it is the snapshot's own.
        let manifest = worker.manifest(&head).unwrap();
        assert!(delivered(
            worker
                .deliver_delta(&manifest.id, merged.version(), &honest)
                .unwrap()
        ));
        assert_eq!(worker.replica(), merged);
    }

    #[test]
    fn a_delta_upload_is_refused_after_the_replica_is_swapped() {
        use mj_core::project_memory::file_content_digest;
        let temp = tempfile::tempdir().unwrap();
        let base = memory_tree(&[("/a.md", "alpha\n".into())]);
        let head = memory_tree(&[("/a.md", "alpha elsewhere\n".into())]);
        let mut worker = DeltaConnection::new(temp.path(), &base);
        let manifest = worker.manifest(&head).unwrap();
        let delta = mj_core::relay::ProjectMemoryDeliverDelta {
            manifest: head.manifest(),
            blobs: [(
                file_content_digest("alpha elsewhere\n"),
                "alpha elsewhere\n".into(),
            )]
            .into(),
        };

        // An in-place reload gives the connection a different replica.
        let original = worker.memory.clone();
        let other = temp.path().join("other");
        worker.memory.root = other.join("replica");
        worker.memory.baseline_root = other.join("baseline");
        mj_core::project_memory::render_memory_tree(&worker.memory.root, &base, false).unwrap();
        mj_core::project_memory::render_memory_tree(&worker.memory.baseline_root, &base, false)
            .unwrap();
        worker
            .deliver_delta(&manifest.id, head.version(), &delta)
            .expect_err("a swapped replica must refuse the delta");
        assert_eq!(worker.replica(), base);
        worker
            .blobs(&manifest.id, &[file_content_digest("alpha\n")])
            .expect_err("a swapped replica drops the frozen snapshot");

        // The original replica was never written.
        worker.memory = original;
        assert_eq!(worker.replica(), base);
    }
}
