use super::*;

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum QuiescedRequest {
    Inspect,
    Retry,
    MutateHousekeeping,
    MutateArchivedState,
}

/// Whether a transfer action changes the shared project-memory tree.
pub(crate) fn project_memory_transfer_mutates(action: &ProjectMemoryTransferAction) -> bool {
    match action {
        ProjectMemoryTransferAction::CommitUpload { .. }
        | ProjectMemoryTransferAction::BeginTurnSnapshot { .. }
        | ProjectMemoryTransferAction::BeginTurnManifest { .. } => true,
        ProjectMemoryTransferAction::BeginSnapshot
        | ProjectMemoryTransferAction::ReadSnapshotPage { .. }
        | ProjectMemoryTransferAction::ReadTurnBlobs { .. }
        | ProjectMemoryTransferAction::BeginUpload { .. }
        | ProjectMemoryTransferAction::AppendUpload { .. }
        | ProjectMemoryTransferAction::Abort { .. } => false,
    }
}

/// Classify every wire request so new variants must choose an admission rule.
pub(crate) fn quiesced_request(request: &RelayRequest) -> QuiescedRequest {
    use QuiescedRequest as Q;
    match request {
        RelayRequest::ProjectMemoryTransfer { action } => {
            if project_memory_transfer_mutates(action) {
                Q::MutateArchivedState
            } else {
                Q::Inspect
            }
        }
        RelayRequest::RequestQuiesce { .. }
        | RelayRequest::Submit { .. }
        | RelayRequest::SubmitPeerMailbox { .. } => Q::Retry,
        RelayRequest::Hello { .. }
        | RelayRequest::Status
        | RelayRequest::Attach { .. }
        | RelayRequest::Acknowledge { .. }
        | RelayRequest::ReadSyncRange { .. }
        | RelayRequest::PrepareSync { .. }
        | RelayRequest::ReleaseSync { .. }
        | RelayRequest::CommandRetentionStatus
        | RelayRequest::BeginLiveBaseline
        | RelayRequest::ReadLiveBaselinePage { .. }
        | RelayRequest::AbortLiveBaseline
        | RelayRequest::ReadQueuedCommand { .. }
        | RelayRequest::ReadCheckpointMailbox { .. }
        | RelayRequest::ReadCheckpointQuotaInput { .. }
        | RelayRequest::ReadCheckpointMailboxPage { .. }
        | RelayRequest::ReadCheckpointNativeUse { .. }
        | RelayRequest::ReadPendingElicitation { .. }
        | RelayRequest::AttachmentPresent { .. }
        | RelayRequest::ReadAttachment { .. }
        | RelayRequest::FileAttachmentPresent { .. }
        | RelayRequest::ReadFileAttachment { .. }
        | RelayRequest::ProjectMemorySnapshot
        | RelayRequest::CpuUsage
        | RelayRequest::CredentialState
        | RelayRequest::ReadCredentials
        | RelayRequest::ReadRetiredLogins { .. }
        | RelayRequest::SkillsState
        | RelayRequest::GithubTokenState
        | RelayRequest::AwsCredentialsState
        | RelayRequest::AwsCredentialsScope
        | RelayRequest::SlopcopLoginState
        | RelayRequest::SubagentRequests
        | RelayRequest::PollSubagentQueue { acknowledged: None }
        | RelayRequest::WaitForChange { .. }
        | RelayRequest::HistoryQuery { .. }
        | RelayRequest::HistoryRequests
        | RelayRequest::GuardianRequests => Q::Inspect,
        RelayRequest::PollSubagentQueue {
            acknowledged: Some(_),
        }
        | RelayRequest::ClaimSubagentRequests { .. }
        | RelayRequest::AntigravityStop { .. }
        | RelayRequest::HoldInPlaceMoveDispatch { .. }
        | RelayRequest::DiscardHeldMoveCommands { .. }
        | RelayRequest::SubmitFront { .. }
        | RelayRequest::ReleaseInPlaceMoveDispatch { .. }
        | RelayRequest::RestartHarnessInPlace { .. }
        | RelayRequest::UpdateCommandRetention { .. }
        | RelayRequest::DrainMailbox { .. }
        | RelayRequest::AckMailbox { .. }
        | RelayRequest::ReserveIdle { .. }
        | RelayRequest::ReserveSuspendIdle { .. }
        | RelayRequest::AckRetiredLogin { .. }
        | RelayRequest::InstallCredentials { .. }
        | RelayRequest::InstallSkills { .. }
        | RelayRequest::InstallGithubToken { .. }
        | RelayRequest::RemoveGithubToken
        | RelayRequest::InstallAwsCredentials { .. }
        | RelayRequest::RemoveAwsCredentials
        | RelayRequest::InstallSlopcopLogin { .. }
        | RelayRequest::RemoveSlopcopLogin
        | RelayRequest::RespondElicitation { .. }
        | RelayRequest::StopBackgroundTask { .. }
        | RelayRequest::SetOperatorAway { .. }
        | RelayRequest::SetSubagentAdmission { .. } => Q::MutateHousekeeping,
        RelayRequest::InstallAttachment { .. }
        | RelayRequest::InstallFileAttachment { .. }
        | RelayRequest::InstallPromptContext { .. }
        | RelayRequest::InstallProjectMemorySnapshot { .. }
        | RelayRequest::ReplaceProjectMemoryTree { .. }
        | RelayRequest::CompleteHistoryRequest { .. }
        | RelayRequest::CompleteGuardianRequest { .. }
        | RelayRequest::CompleteSubagentRequest { .. } => Q::MutateArchivedState,
        RelayRequest::Reviewer { request, .. } => match request {
            mj_core::relay::ReviewerRequest::ResolveRepositories { .. } => Q::Inspect,
            mj_core::relay::ReviewerRequest::CaptureDelta { .. }
            | mj_core::relay::ReviewerRequest::RecordReviewed { .. }
            | mj_core::relay::ReviewerRequest::RecordOverridden { .. }
            | mj_core::relay::ReviewerRequest::SetReviewBase { .. } => Q::MutateArchivedState,
        },
    }
}

pub(crate) struct RequestMutationGuard {
    guard: Option<Arc<crate::runtime_event_channel::QuiesceMutationGuard>>,
    spoil_on_drop: Option<Arc<RelayCell>>,
}

impl Drop for RequestMutationGuard {
    fn drop(&mut self) {
        if let (Some(relay), Some(guard)) = (self.spoil_on_drop.take(), self.guard.take()) {
            relay.write_detached(move |state| {
                let _guard = guard;
                if let Err(error) = state.spoil_checkpoint_cut() {
                    tracing::warn!(%error, "could not invalidate checkpoint cut after archived-state mutation");
                }
            });
        }
    }
}

impl RelayCell {
    /// Admit a non-relay archived-state mutation under `mutation_gate` and
    /// invalidate any live checkpoint cut on drop before releasing the gate.
    pub(crate) fn enter_archived_mutation(self: &Arc<Self>) -> Option<Arc<RequestMutationGuard>> {
        let guard = self.mutation_gate.try_enter()?;
        Some(Arc::new(RequestMutationGuard {
            guard: Some(guard),
            spoil_on_drop: Some(self.clone()),
        }))
    }

    pub(crate) async fn admit_request_mutation(
        self: &Arc<Self>,
        spoil_cut: bool,
    ) -> Result<Arc<RequestMutationGuard>, Box<RelayResponseBody>> {
        let error_body = |code, message: String| {
            Box::new(RelayResponseBody::Error {
                error: RelayProtocolError {
                    code,
                    message,
                    retryable: false,
                    detail: None,
                },
            })
        };
        let guard = self.mutation_gate.try_enter().ok_or_else(|| {
            error_body(
                RelayErrorCode::InvalidState,
                "relay session is quiescing".into(),
            )
        })?;
        if spoil_cut {
            let held = guard.clone();
            self.write(move |relay| {
                let _held = held;
                if relay.is_quiesced() {
                    return Err(error_body(
                        RelayErrorCode::InvalidState,
                        "relay session is quiescing".into(),
                    ));
                }
                relay
                    .spoil_checkpoint_cut()
                    .map_err(|error| error_body(RelayErrorCode::Internal, format!("{error:#}")))
            })
            .await?;
        }
        Ok(Arc::new(RequestMutationGuard {
            guard: Some(guard),
            spoil_on_drop: spoil_cut.then(|| self.clone()),
        }))
    }
}

impl DurableRelay {
    /// Validate the authoritative scan and reserve its idle state under one lock.
    pub(crate) fn reserve_idle_after_antigravity_refresh(
        &mut self,
        envelope: RelayRequestEnvelope,
        synced_epoch: Option<u64>,
        preparation: Option<HarnessPreparation>,
    ) -> RelayResponseEnvelope {
        if let Some(body) = self.envelope_rejection(&envelope) {
            return RelayResponseEnvelope {
                request_id: envelope.request_id,
                protocol_version: envelope.protocol_version,
                body,
            };
        }
        let (RelayRequest::ReserveIdle { command_id }
        | RelayRequest::ReserveSuspendIdle { command_id }) = &envelope.request
        else {
            unreachable!("idle reservation only")
        };
        if self.is_quiesced() {
            return self.handle(envelope);
        }
        if !self.has_handled_command(command_id)
            && (synced_epoch.is_none()
                || (self.background_work == BackgroundWorkPolicy::AntigravityTasks
                    && synced_epoch != Some(self.antigravity_hook_epoch())))
        {
            return RelayResponseEnvelope {
                request_id: envelope.request_id,
                protocol_version: envelope.protocol_version,
                body: RelayResponseBody::Ok {
                    payload: if matches!(envelope.request, RelayRequest::ReserveSuspendIdle { .. })
                    {
                        RelayResponsePayload::SuspendReservation {
                            ordinal: None,
                            refused: Some(
                                mj_core::relay::SuspendBusyReason::UnknownBackgroundWork {
                                    detail: Some(if synced_epoch.is_none() {
                                        "the Antigravity task inventory refresh returned no result"
                                    } else {
                                        "the Antigravity task inventory changed while suspend was checking it"
                                    }.into()),
                                },
                            ),
                        }
                    } else {
                        RelayResponsePayload::IdleReservation { ordinal: None }
                    },
                },
            };
        }
        self.handle_with_preparation(envelope, None, preparation)
    }

    pub fn handle(&mut self, envelope: RelayRequestEnvelope) -> RelayResponseEnvelope {
        self.handle_with_antigravity_stop_baseline(envelope, None)
    }

    /// The outer option says whether the live worker read SQLite. A completed
    /// read can report that the row did not exist.
    pub(crate) fn handle_with_antigravity_stop_baseline(
        &mut self,
        envelope: RelayRequestEnvelope,
        observed_baseline_digest: Option<Option<[u8; 32]>>,
    ) -> RelayResponseEnvelope {
        self.handle_with_preparation(envelope, observed_baseline_digest, None)
    }

    pub(crate) fn handle_with_preparation(
        &mut self,
        envelope: RelayRequestEnvelope,
        observed_baseline_digest: Option<Option<[u8; 32]>>,
        harness_preparation: Option<HarnessPreparation>,
    ) -> RelayResponseEnvelope {
        let before = self.timing;
        let method = envelope.request.method_name();
        let request_id = envelope.request_id.clone();
        let body = self
            .handle_inner(&envelope, observed_baseline_digest, harness_preparation)
            .unwrap_or_else(|error| RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::Internal,
                    message: format!("{error:#}"),
                    retryable: true,
                    detail: None,
                },
            });
        // A completed or released barrier ends the hold on the worker's own
        // writes. The request itself already succeeded, so a journal failure
        // here is reported rather than turned into its answer.
        if let Err(error) = self.settle_held_writes() {
            tracing::error!(
                session_id = %self.snapshot.session_id,
                "could not journal writes held behind a checkpoint barrier: {error:#}"
            );
        }
        let persists = self.timing.journal_appends - before.journal_appends
            + self.timing.snapshot_persists
            - before.snapshot_persists;
        match method {
            "drain_mailbox" => self.timing.drain_mailbox_persists += persists,
            "ack_mailbox" => self.timing.ack_mailbox_persists += persists,
            "acknowledge" => {
                self.timing.acknowledge_snapshot_persists +=
                    self.timing.snapshot_persists - before.snapshot_persists;
            }
            _ => {}
        }
        let protocol_version = match &body {
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::Hello { negotiated, .. },
            } => *negotiated,
            _ => envelope.protocol_version,
        };
        RelayResponseEnvelope {
            request_id,
            protocol_version,
            body,
        }
    }

    /// Everything answered before a request reaches relay state: a usable
    /// request ID, protocol negotiation, and a method this peer's protocol
    /// version admits. `Some` is the response to send instead of handling.
    /// [`Self::take_deferred_attach`] consults the same checks so an attach it
    /// defers is one the normal path would have accepted.
    pub(crate) fn envelope_rejection(
        &self,
        envelope: &RelayRequestEnvelope,
    ) -> Option<RelayResponseBody> {
        if envelope.request_id.trim().is_empty() || envelope.request_id.len() > 256 {
            return Some(relay_error(
                RelayErrorCode::InvalidRequest,
                "request_id is required",
                false,
                None,
            ));
        }
        if let RelayRequest::Hello { supported, .. } = &envelope.request {
            let writer_range = RelayVersionRange {
                min: RELAY_PROTOCOL_VERSION,
                max: RELAY_PROTOCOL_VERSION,
            };
            let Some(negotiated) = writer_range.negotiate(*supported) else {
                return Some(relay_error(
                    RelayErrorCode::IncompatibleProtocol,
                    format!(
                        "controller supports {}-{}, relay supports protocol {}-{}",
                        supported.min, supported.max, writer_range.min, writer_range.max
                    ),
                    false,
                    None,
                ));
            };
            return Some(RelayResponseBody::Ok {
                payload: RelayResponsePayload::Hello {
                    negotiated,
                    relay_version: self.relay_version.clone(),
                    session_id: self.snapshot.session_id.clone(),
                    worker_build: self.worker_build.clone(),
                },
            });
        }
        mj_core::relay::protocol::relay_protocol_rejection(envelope)
    }

    fn handle_inner(
        &mut self,
        envelope: &RelayRequestEnvelope,
        observed_baseline_digest: Option<Option<[u8; 32]>>,
        harness_preparation: Option<HarnessPreparation>,
    ) -> Result<RelayResponseBody> {
        if let Some(body) = self.envelope_rejection(envelope) {
            return Ok(body);
        }
        if self.is_quiesced()
            && matches!(
                quiesced_request(&envelope.request),
                QuiescedRequest::MutateHousekeeping | QuiescedRequest::MutateArchivedState
            )
        {
            return Ok(relay_error(
                RelayErrorCode::InvalidState,
                "relay session is quiescing",
                false,
                None,
            ));
        }

        let payload = match &envelope.request {
            RelayRequest::Hello { .. } => unreachable!(),
            RelayRequest::AntigravityStop {
                conversation_id,
                fully_idle,
                termination_reason,
            } => {
                self.antigravity_stop(
                    conversation_id.as_deref(),
                    *fully_idle,
                    termination_reason.as_deref(),
                    observed_baseline_digest,
                )?;
                RelayResponsePayload::AntigravityStopObserved
            }
            RelayRequest::Attach {
                after_ordinal,
                after_digest,
                known_state_digest,
            } => match self.attach(
                *after_ordinal,
                after_digest,
                known_state_digest.as_deref(),
                harness_preparation,
            )? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::Acknowledge {
                through_ordinal,
                through_digest,
            } => match self.acknowledge(*through_ordinal, through_digest)? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::SubmitPeerMailbox {
                command_id,
                event,
                after_event_keys,
            } => match self.submit_peer_mailbox(command_id, event.clone(), after_event_keys)? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            // Claims are durable queue state, not relay state; the worker
            // socket dispatcher serves them through `SubagentEndpoint`.
            RelayRequest::ClaimSubagentRequests { .. } => {
                return Ok(relay_error(
                    RelayErrorCode::InvalidState,
                    "sub-agent request claims are served by the sub-agent endpoint",
                    false,
                    None,
                ));
            }
            RelayRequest::Submit {
                command_id,
                command,
            } => match self.submit_command(command_id, command.clone())? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::HoldInPlaceMoveDispatch {
                operation_id,
                expected_store_id,
            } => match self.hold_in_place_move_dispatch(operation_id, expected_store_id)? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::DiscardHeldMoveCommands {
                operation_id,
                expected_store_id,
                command_ids,
            } => match self.discard_held_move_commands(
                operation_id,
                expected_store_id,
                command_ids,
            )? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::SubmitFront {
                operation_id,
                expected_store_id,
                command_id,
                command,
            } => match self.submit_front_command(
                operation_id,
                expected_store_id,
                command_id,
                command.clone(),
            )? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::ReleaseInPlaceMoveDispatch {
                expected_harness_restarted,
                operation_id,
                expected_store_id,
            } => match self.release_in_place_move_dispatch(
                operation_id,
                expected_store_id,
                *expected_harness_restarted,
            )? {
                Ok(payload) => payload,
                Err(error) => return Ok(RelayResponseBody::Error { error }),
            },
            RelayRequest::RestartHarnessInPlace { .. } => {
                return Ok(relay_error(
                    RelayErrorCode::InvalidRequest,
                    "restart_harness_in_place is handled by the worker runtime",
                    false,
                    None,
                ));
            }
            RelayRequest::ReadQueuedCommand { command_id } => RelayResponsePayload::QueuedCommand {
                // One admitted command is bounded by RELAY_COMMAND_BYTE_BUDGET,
                // independently of the total size of the durable queue.
                command: self
                    .snapshot
                    .dispatches
                    .get(command_id)
                    .filter(|dispatch| dispatch.command.is_queue_entry())
                    .map(|dispatch| dispatch.command.clone()),
                accepted_ordinal: self
                    .snapshot
                    .handled_commands
                    .get(command_id)
                    .map(|handled| handled.accepted_ordinal),
            },
            RelayRequest::ReadCheckpointMailbox {
                barrier_command_id,
                cut,
            } => match self.checkpoint_mailbox(barrier_command_id, cut)? {
                Ok(mailbox) => {
                    if envelope.protocol_version < RELAY_CHECKPOINT_QUOTA_INPUT_PROTOCOL
                        && (!self.snapshot.quota_interrupted_input.is_empty()
                            || !self.snapshot.quota_prompt_contexts.is_empty()
                            || !self.snapshot.frozen_prompt_contexts.is_empty()
                            || !self.snapshot.steered_prompt_contexts.is_empty())
                    {
                        return Ok(relay_error(
                            RelayErrorCode::InvalidState,
                            "controller cannot preserve quota-interrupted input at this checkpoint",
                            false,
                            None,
                        ));
                    }
                    RelayResponsePayload::CheckpointMailbox { mailbox }
                }
                Err(message) => {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidState,
                        message,
                        false,
                        None,
                    ));
                }
            },
            RelayRequest::ReadCheckpointQuotaInput {
                barrier_command_id,
                cut,
                offset,
            } => {
                if self.checkpoint_native_use(barrier_command_id, cut).is_err() {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidState,
                        "the relay is no longer at this checkpoint cut",
                        false,
                        None,
                    ));
                }
                let mut input = serde_json::json!({
                    "pending": self.snapshot.quota_interrupted_input,
                    "claimed": self.snapshot.quota_prompt_contexts,
                    "frozen_prompt_contexts": self.snapshot.frozen_prompt_contexts,
                });
                if !self.snapshot.steered_prompt_contexts.is_empty() {
                    input["steered"] =
                        serde_json::to_value(&self.snapshot.steered_prompt_contexts)?;
                }
                let text = serde_json::to_string(&input)?;
                let Some(offset) = usize::try_from(*offset)
                    .ok()
                    .filter(|&offset| offset <= text.len() && text.is_char_boundary(offset))
                else {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidRequest,
                        "invalid checkpoint quota input offset",
                        false,
                        None,
                    ));
                };
                let page = |end: usize| RelayResponsePayload::CheckpointQuotaInput {
                    page: text[offset..end].to_owned(),
                    next_offset: (end < text.len()).then_some(end as u64),
                };
                let fits = |payload: &RelayResponsePayload| -> Result<bool> {
                    let response = RelayResponseEnvelope {
                        request_id: envelope.request_id.clone(),
                        protocol_version: envelope.protocol_version,
                        body: RelayResponseBody::Ok {
                            payload: payload.clone(),
                        },
                    };
                    Ok(serde_json::to_vec(&response)?.len().saturating_add(1) <= MAX_FRAME_BYTES)
                };
                let mut low = offset;
                let mut high = offset.saturating_add(MAX_FRAME_BYTES).min(text.len());
                let mut best = offset;
                while low < high {
                    let mid = low + (high - low).div_ceil(2);
                    let mut boundary = mid;
                    while !text.is_char_boundary(boundary) {
                        boundary -= 1;
                    }
                    if fits(&page(boundary))? {
                        low = mid;
                        best = boundary;
                    } else {
                        high = mid - 1;
                    }
                }
                if best == offset && offset != text.len() {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidState,
                        "checkpoint quota input page cannot fit in a relay response frame",
                        false,
                        None,
                    ));
                }
                page(best)
            }
            RelayRequest::ReadCheckpointMailboxPage {
                barrier_command_id,
                cut,
                offset,
            } => {
                let text = match self.checkpoint_mailbox_text(barrier_command_id, cut)? {
                    Ok(text) => text,
                    Err(message) => {
                        return Ok(relay_error(
                            RelayErrorCode::InvalidState,
                            message,
                            false,
                            None,
                        ));
                    }
                };
                let Some(offset) = usize::try_from(*offset)
                    .ok()
                    .filter(|&offset| offset <= text.len() && text.is_char_boundary(offset))
                else {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidRequest,
                        "invalid checkpoint mailbox offset",
                        false,
                        None,
                    ));
                };
                match checkpoint_hold::checkpoint_mailbox_page(
                    text,
                    offset,
                    &envelope.request_id,
                    envelope.protocol_version,
                )? {
                    Ok(payload) => payload,
                    Err(message) => {
                        return Ok(relay_error(
                            RelayErrorCode::InvalidState,
                            message,
                            false,
                            None,
                        ));
                    }
                }
            }
            RelayRequest::ReadCheckpointNativeUse {
                barrier_command_id,
                cut,
                pending_context_offset,
            } => match self.checkpoint_native_use(barrier_command_id, cut) {
                Ok((native_use_evidence, pending_prompt_context)) => {
                    let text =
                        if envelope.protocol_version >= RELAY_CHECKPOINT_PROMPT_CONTEXT_PROTOCOL {
                            pending_prompt_context
                        } else {
                            None
                        };
                    let offset = usize::try_from(pending_context_offset.unwrap_or(0)).ok();
                    let Some(offset) = offset.filter(|&offset| match text {
                        Some(text) => offset <= text.len() && text.is_char_boundary(offset),
                        None => offset == 0,
                    }) else {
                        return Ok(relay_error(
                            RelayErrorCode::InvalidRequest,
                            "invalid checkpoint prompt context offset",
                            false,
                            None,
                        ));
                    };
                    let page = |end: usize, next_context_offset: Option<u64>| {
                        RelayResponsePayload::CheckpointNativeUse {
                            native_use_evidence: native_use_evidence.clone(),
                            pending_prompt_context: text.map(|text| text[offset..end].to_owned()),
                            next_context_offset,
                        }
                    };
                    let fits = |payload: &RelayResponsePayload| -> Result<bool> {
                        let response = RelayResponseEnvelope {
                            request_id: envelope.request_id.clone(),
                            protocol_version: envelope.protocol_version,
                            body: RelayResponseBody::Ok {
                                payload: payload.clone(),
                            },
                        };
                        Ok(serde_json::to_vec(&response)?.len().saturating_add(1)
                            <= MAX_FRAME_BYTES)
                    };
                    let end = text.map_or(0, str::len);
                    if end - offset <= MAX_FRAME_BYTES && fits(&page(end, None))? {
                        page(end, None)
                    } else {
                        let Some(text) = text else {
                            return Ok(relay_error(
                                RelayErrorCode::InvalidState,
                                "checkpoint native-use evidence cannot fit in a relay response frame",
                                false,
                                None,
                            ));
                        };
                        let mut low = offset;
                        let mut high = offset.saturating_add(MAX_FRAME_BYTES).min(end);
                        let mut best = offset;
                        while low < high {
                            let mid = low + (high - low).div_ceil(2);
                            let mut boundary = mid;
                            while !text.is_char_boundary(boundary) {
                                boundary -= 1;
                            }
                            let candidate = page(boundary, Some(boundary as u64));
                            if fits(&candidate)? {
                                low = mid;
                                best = boundary;
                            } else {
                                high = mid - 1;
                            }
                        }
                        if best == offset {
                            return Ok(relay_error(
                                RelayErrorCode::InvalidState,
                                "checkpoint prompt context cannot fit in a relay response frame",
                                false,
                                None,
                            ));
                        }
                        page(best, Some(best as u64))
                    }
                }
                Err(message) => {
                    return Ok(relay_error(
                        RelayErrorCode::InvalidState,
                        message,
                        false,
                        None,
                    ));
                }
            },
            RelayRequest::ReadPendingElicitation { elicitation_id } => {
                RelayResponsePayload::PendingElicitation {
                    request: self
                        .snapshot
                        .pending_elicitations
                        .get(elicitation_id)
                        .cloned()
                        .flatten(),
                }
            }
            RelayRequest::BeginLiveBaseline
            | RelayRequest::ReadLiveBaselinePage { .. }
            | RelayRequest::AbortLiveBaseline => {
                bail!("live baseline download requires its owning connection")
            }
            RelayRequest::CommandRetentionStatus => RelayResponsePayload::CommandRetentionState {
                legacy_pending: self.snapshot.legacy_command_retention,
                operation_ids: self.snapshot.command_retention.keys().cloned().collect(),
            },
            RelayRequest::UpdateCommandRetention {
                operation_id,
                command_ids,
                reconcile_legacy,
            } => {
                if !reconcile_legacy || self.snapshot.legacy_command_retention {
                    let mut next = self.snapshot.clone();
                    if let Some(operation_id) = operation_id {
                        super::commands::validate_identifier(
                            operation_id,
                            "retention operation id",
                        )?;
                        if command_ids.is_empty() {
                            next.command_retention.remove(operation_id);
                        } else {
                            next.command_retention
                                .insert(operation_id.clone(), command_ids.clone());
                        }
                    } else {
                        anyhow::ensure!(
                            *reconcile_legacy && command_ids.is_empty(),
                            "retention requires an operation identity"
                        );
                    }
                    // This publication precedes any following Submit on the connection.
                    // A stale upgrade reconciliation becomes a no-op after this point.
                    // Operation pin updates do not own the upgrade hold: a
                    // different pending Move may still need reconciliation.
                    if *reconcile_legacy {
                        next.legacy_command_retention = false;
                    }
                    self.commit_snapshot(next)?;
                }
                RelayResponsePayload::CommandRetentionUpdated
            }
            RelayRequest::Status => {
                let state = self.operational_state();
                ensure_serialized_budget(
                    &state,
                    RELAY_STATE_BYTE_BUDGET,
                    "relay operational state",
                )?;
                RelayResponsePayload::Status(state)
            }
            RelayRequest::DrainMailbox {
                hook_event,
                conversation_id,
                initial_num_steps,
            } => self.drain_mailbox_with_initial_steps(
                hook_event,
                conversation_id.as_deref(),
                *initial_num_steps,
            )?,
            RelayRequest::AckMailbox { lease_id } => self.ack_mailbox(lease_id)?,
            RelayRequest::ReserveSuspendIdle { command_id } => {
                let already_accepted = self.snapshot.handled_commands.contains_key(command_id);
                let prior_dispatch = self
                    .snapshot
                    .dispatches
                    .get(command_id)
                    .filter(|d| matches!(d.command, RelayCommand::BeginCheckpoint { .. }));
                let prior = prior_dispatch.map(|d| d.command.clone());
                let barrier_live = self.snapshot.checkpoint_barrier.as_deref()
                    == Some(command_id.as_str())
                    || prior_dispatch.is_some_and(|d| {
                        matches!(
                            d.state,
                            RelayDispatchState::Queued
                                | RelayDispatchState::Pending
                                | RelayDispatchState::InFlight
                        )
                    })
                    || self.snapshot.execution == RelayExecutionState::Closed;
                let ignore_barrier =
                    (already_accepted && barrier_live).then_some(command_id.as_str());
                let refused = self
                    .suspend_busy_reason_ignoring_barrier(
                        harness_preparation.as_ref(),
                        ignore_barrier,
                    )
                    .or_else(|| {
                        (already_accepted && !barrier_live)
                            .then_some(mj_core::relay::SuspendBusyReason::ActiveCheckpointBarrier {
                                detail: Some("this suspend reservation was already cancelled or released; a new mj suspend starts a fresh request".into()),
                            })
                    });
                if let Some(reason) = refused {
                    tracing::info!(%command_id, %reason, "refusing suspend reservation");
                    RelayResponsePayload::SuspendReservation {
                        ordinal: None,
                        refused: Some(reason),
                    }
                } else {
                    let barrier = prior.unwrap_or(RelayCommand::BeginCheckpoint {
                        reason: Some("atomic suspend reservation".into()),
                        preserves_uncertain_steering: true,
                    });
                    match self.submit_command(command_id, barrier)? {
                        Ok(RelayResponsePayload::Accepted { ordinal, .. }) => {
                            RelayResponsePayload::SuspendReservation {
                                ordinal: Some(ordinal),
                                refused: None,
                            }
                        }
                        Ok(_) => unreachable!("barrier submission returns accepted ordinal"),
                        Err(error) => return Ok(RelayResponseBody::Error { error }),
                    }
                }
            }
            RelayRequest::ReserveIdle { command_id } => {
                let already_accepted = self.snapshot.handled_commands.contains_key(command_id);
                // Monitors and reviewer work are part of the one idle verdict.
                // A repeated command id confirms a barrier already accepted
                // without asking again whether the session is idle, but live
                // monitors and reviewer work still refuse it.
                let refused = match self.verdict_harness {
                    Some(harness) => {
                        let context = mj_core::activity::IdleContext::new(
                            harness,
                            mj_core::activity::WorkerReplacement::Other,
                        )
                        .with_worker_admissions(
                            self.active_monitors.len(),
                            self.reviewer_admissions.len(),
                        );
                        if already_accepted {
                            context.worker_admissions_block()
                        } else {
                            !self
                                .operational_state()
                                .idle_for(&context, epoch_millis())
                                .is_idle()
                        }
                    }
                    // Without a harness there is no verdict.
                    None => {
                        !already_accepted
                            || !self.active_monitors.is_empty()
                            || !self.reviewer_admissions.is_empty()
                    }
                };
                if refused {
                    RelayResponsePayload::IdleReservation { ordinal: None }
                } else {
                    let accepted = self
                        .snapshot
                        .dispatches
                        .get(command_id)
                        .filter(|_| already_accepted)
                        .map(|dispatch| &dispatch.command);
                    let barrier =
                        mj_core::activity::reservation_barrier(accepted, envelope.protocol_version);
                    match self.submit_command(command_id, barrier)? {
                        Ok(RelayResponsePayload::Accepted { ordinal, .. }) => {
                            RelayResponsePayload::IdleReservation {
                                ordinal: Some(ordinal),
                            }
                        }
                        Ok(_) => unreachable!("barrier submission returns its accepted ordinal"),
                        Err(error) => return Ok(RelayResponseBody::Error { error }),
                    }
                }
            }
            RelayRequest::InstallPromptContext { text } => {
                self.install_prompt_context(text.clone())?;
                RelayResponsePayload::PromptContextInstalled
            }
            RelayRequest::RequestQuiesce { .. }
            | RelayRequest::PrepareSync { .. }
            | RelayRequest::ReadSyncRange { .. }
            | RelayRequest::ReleaseSync { .. }
            | RelayRequest::AttachmentPresent { .. }
            | RelayRequest::InstallAttachment { .. }
            | RelayRequest::ReadAttachment { .. }
            | RelayRequest::FileAttachmentPresent { .. }
            | RelayRequest::InstallFileAttachment { .. }
            | RelayRequest::ReadFileAttachment { .. }
            | RelayRequest::CpuUsage
            | RelayRequest::CredentialState
            | RelayRequest::AwsCredentialsState
            | RelayRequest::InstallAwsCredentials { .. }
            | RelayRequest::RemoveAwsCredentials
            | RelayRequest::AwsCredentialsScope
            | RelayRequest::SlopcopLoginState
            | RelayRequest::InstallSlopcopLogin { .. }
            | RelayRequest::RemoveSlopcopLogin
            | RelayRequest::ReadRetiredLogins { .. }
            | RelayRequest::AckRetiredLogin { .. }
            | RelayRequest::ReadCredentials
            | RelayRequest::InstallCredentials { .. }
            | RelayRequest::SkillsState
            | RelayRequest::InstallSkills { .. }
            | RelayRequest::GithubTokenState
            | RelayRequest::InstallGithubToken { .. }
            | RelayRequest::RemoveGithubToken
            | RelayRequest::ProjectMemorySnapshot
            | RelayRequest::ProjectMemoryTransfer { .. }
            | RelayRequest::HistoryQuery { .. }
            | RelayRequest::CompleteHistoryRequest { .. }
            | RelayRequest::CompleteGuardianRequest { .. }
            | RelayRequest::InstallProjectMemorySnapshot { .. }
            | RelayRequest::ReplaceProjectMemoryTree { .. }
            | RelayRequest::CompleteSubagentRequest { .. }
            | RelayRequest::PollSubagentQueue { .. }
            | RelayRequest::WaitForChange { .. }
            | RelayRequest::SetSubagentAdmission { .. }
            | RelayRequest::SetOperatorAway { .. } => {
                return Ok(relay_error(
                    RelayErrorCode::InvalidState,
                    "connection-only requests must be handled by the live relay transport",
                    false,
                    None,
                ));
            }
            RelayRequest::SubagentRequests => RelayResponsePayload::SubagentRequests {
                requests: Vec::new(),
                results: Vec::new(),
            },
            // A durable-only relay has no live history broker. The worker's
            // connection transport intercepts this when a broker is present.
            RelayRequest::HistoryRequests => RelayResponsePayload::HistoryRequests {
                requests: Vec::new(),
            },
            // The live connection owns the worker's pending reviews. A
            // sealed relay serving only the journal has none.
            RelayRequest::GuardianRequests => RelayResponsePayload::GuardianRequests {
                requests: Vec::new(),
            },
            RelayRequest::RespondElicitation { .. } => {
                return Ok(relay_error(
                    RelayErrorCode::InvalidState,
                    "elicitation responses must be handled by the live relay transport",
                    false,
                    None,
                ));
            }
            RelayRequest::StopBackgroundTask { .. } => {
                return Ok(relay_error(
                    RelayErrorCode::InvalidState,
                    "background task stops must be handled by the live relay transport",
                    false,
                    None,
                ));
            }
            RelayRequest::Reviewer { .. } => {
                // The reviewer has its own relay and its own harness process.
                // Only the live worker transport owns both, so this relay
                // never answers for it.
                return Ok(relay_error(
                    RelayErrorCode::InvalidState,
                    "reviewer requests must be handled by the live relay transport",
                    false,
                    None,
                ));
            }
        };
        Ok(RelayResponseBody::Ok { payload })
    }

    pub fn install_prompt_context(&mut self, text: String) -> Result<()> {
        anyhow::ensure!(!self.is_quiesced(), "relay session is quiescing");
        if text.trim().is_empty() {
            bail!("pending prompt context is empty");
        }
        if self.snapshot.active_prompt.is_some()
            || self
                .snapshot
                .pending_prompt_context
                .as_ref()
                .is_some_and(|context| context.attached_command_id.is_some())
        {
            bail!("cannot replace prompt context while its prompt is active");
        }
        let mut next = self.snapshot.clone();
        match next.pending_prompt_context.as_mut() {
            Some(context) if context.text != text => {
                context.text.push_str("\n\n");
                context.text.push_str(&text);
            }
            Some(_) => {}
            None => {
                next.pending_prompt_context = Some(PendingPromptContext {
                    text,
                    attached_command_id: None,
                });
            }
        }
        self.commit_snapshot(next)
    }

    fn attach(
        &mut self,
        after_ordinal: u64,
        after_digest: &str,
        known_state_digest: Option<&str>,
        harness_preparation: Option<HarnessPreparation>,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if let Err(error) = self.validate_db_cursor(after_ordinal, after_digest) {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::Desynchronized,
                error.to_string(),
                false,
                Some(self.db_desynchronized_detail(after_ordinal, after_digest)),
            )));
        }
        let result = self
            .prepare_raw_attach(
                String::new(),
                0,
                after_ordinal,
                after_digest,
                known_state_digest,
                harness_preparation,
            )
            .and_then(|raw| raw.finish_payload());
        match result {
            Ok(payload) => Ok(Ok(payload)),
            Err(error) => {
                if let Some(corrupt) = error.downcast_ref::<db::UnreadableRelayOutbox>() {
                    return Ok(Err(self.desynchronized_after_unreadable_outbox(
                        after_ordinal,
                        after_digest,
                        corrupt.recover_after,
                        corrupt.detail.clone(),
                    )?));
                }
                Err(error)
            }
        }
    }

    fn acknowledge(
        &mut self,
        through_ordinal: u64,
        through_digest: &str,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if let Err(error) = self.validate_db_cursor(through_ordinal, through_digest) {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::Desynchronized,
                error.to_string(),
                false,
                Some(self.db_desynchronized_detail(through_ordinal, through_digest)),
            )));
        }
        if through_ordinal > self.snapshot.acknowledged_through {
            self.snapshot.acknowledged_through = through_ordinal;
            self.snapshot.acknowledged_digest = through_digest.to_owned();
        }
        Ok(Ok(RelayResponsePayload::Acknowledged {
            through_ordinal: self.snapshot.acknowledged_through,
            through_digest: self.snapshot.acknowledged_digest.clone(),
        }))
    }
}

impl DurableRelay {
    pub(super) fn has_no_live_harness(&self, preparation: Option<&HarnessPreparation>) -> bool {
        self.checkpoint_only || matches!(preparation, Some(HarnessPreparation::Failed { .. }))
    }

    pub(super) fn suspend_busy_reason(
        &self,
        preparation: Option<&HarnessPreparation>,
    ) -> Option<mj_core::relay::SuspendBusyReason> {
        self.suspend_busy_reason_ignoring_barrier(preparation, None)
    }

    fn suspend_busy_reason_ignoring_barrier(
        &self,
        preparation: Option<&HarnessPreparation>,
        ignore_barrier: Option<&str>,
    ) -> Option<mj_core::relay::SuspendBusyReason> {
        use mj_core::relay::SuspendBusyReason as R;
        if !self.active_monitors.is_empty() {
            return Some(R::LiveMonitor {
                count: self.active_monitors.len(),
                description: self
                    .active_monitors
                    .values()
                    .next()
                    .map(|monitor| monitor.description.clone()),
            });
        }
        if !self.reviewer_admissions.is_empty() {
            let work: Vec<&str> = self
                .reviewer_admissions
                .values()
                .map(String::as_str)
                .collect();
            return Some(R::ReviewInProgress {
                detail: Some(format!("reviewer work is running: {}", work.join(", "))),
            });
        }
        if self.snapshot.review_open {
            return Some(R::ReviewInProgress {
                detail: Some("a review of this session's work is still open".into()),
            });
        }
        let mut state = self.operational_state();
        let other_active_barrier = state
            .checkpoint_barrier
            .as_deref()
            .is_some_and(|active| ignore_barrier != Some(active));
        if other_active_barrier {
            return Some(R::ActiveCheckpointBarrier {
                detail: Some("another checkpoint of this session is in progress".into()),
            });
        }
        if self.pending_checkpoint_barrier_other_than(ignore_barrier) {
            return Some(R::ActiveCheckpointBarrier {
                detail: Some("another checkpoint of this session is waiting to start".into()),
            });
        }
        if ignore_barrier.is_some() && state.checkpoint_barrier.as_deref() == ignore_barrier {
            state.checkpoint_barrier = None;
        }
        let no_live_harness = self.has_no_live_harness(preparation);
        let facts = state.facts();
        let now_ms = epoch_millis();
        // The assessment of the last turn (Pending or Failed) is deliberately
        // not a reason: it lives in the durable snapshot, which a checkpoint
        // carries, and the resumed worker classifies it again.
        let busy_turn_fact = state.running_turn_or_retry().or_else(|| {
            [
                (
                    !state.tools_in_flight.is_empty(),
                    "a tool call is in flight",
                ),
                (
                    state.clear_context_started_at_ms.is_some(),
                    "a context clear is in progress",
                ),
                (state.steering.is_some(), "steering is settling"),
                (
                    state.authentication_retry_intent.is_some(),
                    "an authentication retry is waiting",
                ),
                (
                    self.in_place_harness_restart_in_flight.is_some(),
                    "an in-place harness restart is in flight",
                ),
                (self.session_setup, "session setup is running"),
                (
                    !self.kimi_task_settlements_pending.is_empty(),
                    "Kimi task settlements are pending",
                ),
                (facts.goal_pending_resume, "a goal is pending resume"),
                (facts.goal_decision, "a goal decision is pending"),
                (
                    mj_core::activity::turn_imminent(&facts, now_ms),
                    "a notification turn is imminent",
                ),
                (
                    !no_live_harness && facts.acp_ready == Some(false),
                    "the harness session is still opening",
                ),
                // Last, so that a specific fact which also sets the flag (a
                // context clear, a steer) names itself instead.
                (
                    !matches!(
                        state.execution,
                        RelayExecutionState::Idle | RelayExecutionState::Closed
                    ),
                    "execution is not idle",
                ),
            ]
            .into_iter()
            .find_map(|(fired, name)| fired.then_some(name))
        });
        if let Some(detail) = busy_turn_fact {
            return Some(R::RunningOrStartingTurn {
                detail: Some(detail.into()),
            });
        }
        let active: Vec<String> = [
            (state.background_commands.len(), "background command(s)"),
            (state.native_agent_count, "native agent(s)"),
            (state.active_agent_terminals.len(), "agent terminal(s)"),
            (state.active_user_shells.len(), "open user shell(s)"),
        ]
        .into_iter()
        .filter(|(count, _)| *count > 0)
        .map(|(count, kind)| format!("{count} {kind}"))
        .collect();
        if !active.is_empty() {
            return Some(R::BackgroundTask {
                detail: active.join(", "),
            });
        }
        if !no_live_harness {
            if state.background_work_known == Some(false) {
                return Some(R::UnknownBackgroundWork {
                    detail: Some(
                        "the provider's background task inventory is not synchronized yet".into(),
                    ),
                });
            }
            // The idle verdict says busy while the quiet check says quiet:
            // name what the verdict is waiting for.
            if let Some(h) = self.verdict_harness {
                let verdict = state.idle_for(
                    &mj_core::activity::IdleContext::new(
                        h,
                        mj_core::activity::WorkerReplacement::Other,
                    ),
                    now_ms,
                );
                if !verdict.is_idle()
                    && matches!(
                        mj_core::activity::quiet_at(&facts, now_ms),
                        mj_core::activity::Quiet::Yes
                    )
                {
                    return Some(R::UnknownBackgroundWork {
                        detail: Some(format!(
                            "the idle check is waiting for: {}",
                            verdict.reasons().join("; ")
                        )),
                    });
                }
            }
        }
        if !state.queued_prompts.is_empty() || facts.queued_commands > 0 {
            let count = state.queued_prompts.len().max(facts.queued_commands);
            return Some(R::QueuedPrompts {
                count,
                detail: Some(format!("{count} queued prompt(s) are waiting to be sent")),
            });
        }
        let mailbox_keys: std::collections::BTreeSet<_> = state
            .undelivered_mailbox_event_keys
            .iter()
            .chain(
                self.active_hook_lease
                    .iter()
                    .flat_map(|lease| lease.events.iter().map(|event| &event.key)),
            )
            .collect();
        if !mailbox_keys.is_empty() {
            return Some(R::UndeliveredMailbox {
                count: mailbox_keys.len(),
                detail: Some(format!(
                    "{} mailbox event(s) are awaiting delivery",
                    mailbox_keys.len()
                )),
            });
        }
        if !no_live_harness {
            match mj_core::activity::quiet_at(&facts, now_ms) {
                mj_core::activity::Quiet::Barrier => {
                    return Some(R::ActiveCheckpointBarrier {
                        detail: Some("a checkpoint barrier is active".into()),
                    });
                }
                mj_core::activity::Quiet::No(reason) => {
                    return Some(R::RunningOrStartingTurn {
                        detail: Some(format!("the session is not quiet: {reason}")),
                    });
                }
                mj_core::activity::Quiet::Yes => {}
            }
        }
        if ignore_barrier.is_some() && self.cut_spoiled_for.as_deref() == ignore_barrier {
            return Some(R::BackgroundTask {
                detail: "background work started after suspend reservation".into(),
            });
        }
        if ignore_barrier.is_some() && self.hold_ended_for.as_deref() == ignore_barrier {
            return Some(R::RunningOrStartingTurn {
                detail: Some("relay state changed while suspend was checking the session".into()),
            });
        }
        None
    }
}
