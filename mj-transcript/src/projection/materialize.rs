use super::*;
use mj_core::hex::lower_hex;

/// Convert a transcript projection into the controller's canonical logical
/// session. The chat view and the native importers both build [`ChatEntry`]
/// values first and land here; live relay sessions are projected directly
/// from relay events instead.
pub fn materialized_session_from_entries(
    session_id: &str,
    entries: &[ChatEntry],
    latest_seq: u64,
    phase: WorkerPhase,
    configuration: mj_core::state::SessionConfiguration,
    queued_prompts: Vec<MaterializedQueuedPrompt>,
    pending_elicitations: Vec<mj_core::elicitation::ElicitationRequest>,
) -> MaterializedSession {
    let mut stable_ids = BTreeSet::new();
    let transcript = entries
        .iter()
        .filter(|entry| entry.start_seq > 0)
        .map(|entry| {
            let base_id = match entry.role {
                ChatRole::User => entry
                    .source
                    .0
                    .as_ref()
                    .map(|item| &item.stable_id)
                    .or(entry.message_id.as_ref())
                    .filter(|id| id.starts_with(mj_core::transcript::ELICITATION_REPLY_ITEM_PREFIX))
                    .cloned()
                    .unwrap_or_else(|| format!("user:{}", entry.start_seq)),
                ChatRole::Message => mj_core::transcript::message_item_id(
                    &entry
                        .incoming_message
                        .as_ref()
                        .expect("message entry metadata")
                        .key,
                ),
                ChatRole::Agent => entry.message_id.as_ref().map_or_else(
                    || format!("agent:{}", entry.start_seq),
                    |id| format!("agent:{id}"),
                ),
                ChatRole::Thought => entry.message_id.as_ref().map_or_else(
                    || format!("thought:{}", entry.start_seq),
                    |id| format!("thought:{id}"),
                ),
                ChatRole::Tool => entry
                    .tool_call_id
                    .as_ref()
                    .map_or_else(|| crate::tool_item_id(entry.start_seq), crate::tool_item_id),
                ChatRole::Plan => format!("plan:{}", entry.start_seq),
                ChatRole::PlanProposal => format!("plan-proposal:{}", entry.start_seq),
                ChatRole::System => format!("system:{}", entry.start_seq),
            };
            let stable_id = if stable_ids.insert(base_id.clone()) {
                base_id
            } else {
                format!("{base_id}:{}", entry.start_seq)
            };
            let body = match entry.role {
                ChatRole::User => TranscriptBody::User {
                    content: vec![serde_json::json!({
                        "type": "text",
                        "text": entry.text,
                    })],
                },
                ChatRole::Message => TranscriptBody::Message {
                    event: entry
                        .incoming_message
                        .clone()
                        .expect("message entry metadata"),
                },
                ChatRole::Agent | ChatRole::Thought => {
                    let mut chunk =
                        ContentChunk::new(ContentBlock::Text(TextContent::new(entry.text.clone())));
                    if let Some(message_id) = &entry.message_id {
                        chunk = chunk.message_id(message_id.as_str());
                    }
                    let chunks = vec![
                        serde_json::to_value(chunk)
                            .expect("ACP content chunk serialization cannot fail"),
                    ];
                    if entry.role == ChatRole::Agent {
                        TranscriptBody::Agent {
                            chunks,
                            streaming: false,
                        }
                    } else {
                        TranscriptBody::Thought {
                            chunks,
                            streaming: false,
                        }
                    }
                }
                ChatRole::Tool => {
                    let call_id = entry
                        .tool_call_id
                        .clone()
                        .unwrap_or_else(|| stable_id.clone());
                    let content = entry
                        .tool_content
                        .iter()
                        .cloned()
                        .map(|text| {
                            ToolCallContent::from(ContentBlock::Text(TextContent::new(text)))
                        })
                        .collect();
                    let mut call = ToolCall::new(call_id, entry.text.clone())
                        .status(match entry.tool_status.unwrap_or(ToolStatus::Pending) {
                            ToolStatus::Pending => ToolCallStatus::Pending,
                            ToolStatus::Running => ToolCallStatus::InProgress,
                            ToolStatus::Completed => ToolCallStatus::Completed,
                            ToolStatus::Failed => ToolCallStatus::Failed,
                        })
                        .content(content);
                    if let Some(input) = &entry.tool_input {
                        call = call.raw_input(input.clone());
                    }
                    let mut raw_output = serde_json::Map::new();
                    if let Some(error) = &entry.tool_error {
                        raw_output.insert("error".into(), serde_json::Value::String(error.clone()));
                    }
                    if !entry.tool_diffstats.is_empty() || !entry.tool_locations.is_empty() {
                        raw_output.insert(
                            "legacyDiffstats".into(),
                            serde_json::json!(entry.tool_diffstats),
                        );
                        raw_output.insert(
                            "legacyLocations".into(),
                            serde_json::json!(entry.tool_locations),
                        );
                    }
                    if !raw_output.is_empty() {
                        call = call.raw_output(serde_json::Value::Object(raw_output));
                    }
                    let presentation = entry
                        .tool_presentation
                        .clone()
                        .or_else(|| Some(tool_call_presentation(&call)))
                        .map(Box::new);
                    TranscriptBody::Tool {
                        call: (serde_json::to_value(call)
                            .expect("ACP tool call serialization cannot fail"))
                        .into(),
                        terminal_outputs: Vec::new(),
                        terminal_refs: Vec::new(),
                        presentation,
                    }
                }
                ChatRole::Plan => TranscriptBody::Plan {
                    plan: serde_json::to_value(Plan::new(
                        entry
                            .plan
                            .iter()
                            .map(|line| {
                                PlanEntry::new(
                                    line.text.clone(),
                                    PlanEntryPriority::Medium,
                                    match line.status {
                                        PlanStatus::Pending => PlanEntryStatus::Pending,
                                        PlanStatus::Running => PlanEntryStatus::InProgress,
                                        PlanStatus::Completed => PlanEntryStatus::Completed,
                                    },
                                )
                            })
                            .collect(),
                    ))
                    .expect("ACP plan serialization cannot fail"),
                },
                ChatRole::PlanProposal => TranscriptBody::PlanProposal {
                    proposal_id: format!("legacy:{}", entry.start_seq),
                    plan: entry.text.clone(),
                },
                ChatRole::System => TranscriptBody::System {
                    text: entry.text.clone(),
                },
            };
            let timestamp = entry.recorded_at_ms.unwrap_or_default();
            Arc::new(TranscriptItem {
                stable_id,
                position: entry.start_seq,
                latest_content_event_ordinal: (entry.role == ChatRole::Agent).then_some(entry.seq),
                created_at_ms: timestamp,
                last_changed_at_ms: timestamp,
                body,
            })
        })
        .collect::<Vec<_>>();
    let started_at_ms = entries
        .iter()
        .rev()
        .find(|entry| entry.role == ChatRole::User)
        .and_then(|entry| entry.recorded_at_ms)
        .unwrap_or_default();
    let applied_event_digest = if latest_seq == 0 {
        RELAY_EVENT_GENESIS_DIGEST.to_owned()
    } else {
        let mut digest = Sha256::new();
        digest.update(b"hel-imported-transcript-frontier-v1\0");
        digest.update(session_id.as_bytes());
        digest.update(latest_seq.to_le_bytes());
        lower_hex(digest.finalize())
    };
    MaterializedSession {
        session_id: session_id.to_owned(),
        applied_event_ordinal: latest_seq,
        applied_event_digest,
        last_activity_at_ms: entries
            .iter()
            .filter_map(|entry| entry.recorded_at_ms)
            .max(),
        execution: match phase {
            WorkerPhase::Idle => MaterializedExecutionState::Idle,
            WorkerPhase::Running => MaterializedExecutionState::Running { started_at_ms },
            WorkerPhase::Closing => MaterializedExecutionState::Closing,
            WorkerPhase::Closed => MaterializedExecutionState::Closed,
        },
        session_title: None,
        configuration,
        transcript,
        queued_prompts,
        pending_elicitations,
        // Imported transcripts have no relay command journal, so no turn
        // identity can be reconstructed for them.
        active_turn: None,
        last_turn_outcome: None,
        last_command_result: None,
    }
}

/// Project the relay events a native importer synthesized into the canonical
/// logical session it archives. Importers replay a harness transcript as
/// prompts, turn boundaries, and agent or thought text; the entry building
/// itself is [`crate::transcript`]'s, so an imported transcript reads
/// exactly as the same events would in the chat view.
pub fn imported_materialized_session(
    session_id: &str,
    events: &[SequencedEvent],
) -> MaterializedSession {
    let mut entries = Vec::new();
    let mut phase = WorkerPhase::Idle;
    let mut latest_seq = 0;
    for event in events {
        if event.seq <= latest_seq {
            continue;
        }
        apply_imported_event(&mut entries, &mut phase, event);
        latest_seq = event.seq;
    }
    materialized_session_from_entries(
        session_id,
        &entries,
        latest_seq,
        phase,
        Default::default(),
        Vec::new(),
        Vec::new(),
    )
}

/// The transcript and lifecycle effect of one imported relay event. The chat
/// view applies the same effect alongside its own view state.
pub(super) fn apply_imported_event(
    entries: &mut Vec<ChatEntry>,
    phase: &mut WorkerPhase,
    event: &SequencedEvent,
) {
    match &event.event {
        WorkerEvent::PromptAccepted { text, .. } => {
            *phase = WorkerPhase::Running;
            entries.push(
                ChatEntry::plain(event.seq, ChatRole::User, text)
                    .with_recorded_at(event.recorded_at_ms),
            );
        }
        WorkerEvent::QueuedPromptPromoted { prompt, .. } => {
            *phase = WorkerPhase::Running;
            entries.push(
                ChatEntry::plain(event.seq, ChatRole::User, &prompt.text)
                    .with_recorded_at(event.recorded_at_ms),
            );
        }
        WorkerEvent::TurnCompleted => *phase = WorkerPhase::Idle,
        WorkerEvent::Cancelled => *phase = WorkerPhase::Running,
        WorkerEvent::Closing => *phase = WorkerPhase::Closing,
        WorkerEvent::Closed => *phase = WorkerPhase::Closed,
        WorkerEvent::Adapter { payload, .. } => {
            let runtime =
                match serde_json::from_value::<mj_core::acp::RuntimeEvent>(payload.clone()) {
                    Ok(runtime) => runtime,
                    Err(error) => {
                        tracing::warn!(
                            seq = event.seq,
                            %error,
                            "ignoring malformed persisted runtime event"
                        );
                        return;
                    }
                };
            crate::transcript::apply_runtime_event_to_entries(
                entries,
                event.seq,
                event.recorded_at_ms,
                runtime,
            );
        }
        _ => {}
    }
}

/// Build the canonical snapshot from a borrowed projection. Transcript items
/// are shared by pointer, so this clones the handles and converts each body
/// once; use [`canonical_session_from_materialized_owned`] when the caller can
/// give the projection up.
pub fn canonical_session_from_materialized(
    materialized: &MaterializedSession,
) -> Result<CanonicalSessionSnapshot> {
    canonical_session_from_materialized_owned(materialized.clone())
}

/// Build the canonical snapshot by consuming the projection. Each transcript
/// item is converted and then dropped, and an item nobody else shares has its
/// strings and chunks moved rather than copied, so the projection and the
/// snapshot never both hold the whole conversation at once.
pub fn canonical_session_from_materialized_owned(
    materialized: MaterializedSession,
) -> Result<CanonicalSessionSnapshot> {
    let MaterializedSession {
        applied_event_ordinal,
        applied_event_digest,
        last_activity_at_ms,
        execution,
        session_title,
        configuration,
        transcript,
        queued_prompts,
        ..
    } = materialized;
    let transcript = transcript
        .into_iter()
        .map(|item| {
            // An item nobody else holds gives up its body. A live connection's
            // view can share one; convert that from the shared reference, as a
            // deep clone would hold a third copy of a large tool body.
            Ok(match Arc::try_unwrap(item) {
                Ok(item) => canonical_item_owned(item),
                Err(shared) => canonical_item_shared(&shared),
            })
        })
        .collect::<Result<Vec<_>>>()?;
    Ok(CanonicalSessionSnapshot {
        uncertain_steering: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        // Worker-owned: the checkpoint reads it from the relay at the cut.
        mailbox: None,
        native_use_evidence: None,
        pending_prompt_context: None,
        event_frontier: applied_event_ordinal,
        event_frontier_digest: applied_event_digest,
        session: CanonicalSessionState {
            execution: match execution {
                MaterializedExecutionState::Idle => CanonicalExecutionState::Idle,
                MaterializedExecutionState::Running { started_at_ms } => {
                    CanonicalExecutionState::Running { started_at_ms }
                }
                MaterializedExecutionState::Closing => CanonicalExecutionState::Closing,
                MaterializedExecutionState::Closed => CanonicalExecutionState::Closed,
            },
            last_activity_at_ms,
            session_title,
            configuration,
        },
        transcript,
        queued_prompts: canonical_queued_prompts_from_materialized(queued_prompts),
    })
}

pub fn canonical_queued_prompts_from_materialized(
    queued_prompts: Vec<MaterializedQueuedPrompt>,
) -> Vec<CanonicalQueuedPrompt> {
    queued_prompts
        .into_iter()
        .map(|prompt| CanonicalQueuedPrompt {
            command_id: prompt.command_id,
            kind: match prompt.kind {
                QueuedCommandKind::Prompt => CanonicalQueuedCommandKind::Prompt,
                QueuedCommandKind::SetConfig { key, value } => {
                    CanonicalQueuedCommandKind::SetConfig { key, value }
                }
            },
            content: prompt.content,
            queued_at_ms: prompt.queued_at_ms,
        })
        .collect()
}

fn canonical_item_owned(item: TranscriptItem) -> CanonicalTranscriptItem {
    let TranscriptItem {
        stable_id,
        position,
        latest_content_event_ordinal,
        created_at_ms,
        last_changed_at_ms,
        body,
    } = item;
    let body = match body {
        TranscriptBody::User { content } => CanonicalTranscriptBody::User { content },
        TranscriptBody::Message { event } => CanonicalTranscriptBody::Message { event },
        TranscriptBody::Agent { chunks, streaming } => {
            CanonicalTranscriptBody::Agent { chunks, streaming }
        }
        TranscriptBody::Thought { chunks, streaming } => {
            CanonicalTranscriptBody::Thought { chunks, streaming }
        }
        TranscriptBody::Tool {
            call,
            terminal_outputs,
            terminal_refs,
            presentation,
        } => CanonicalTranscriptBody::Tool {
            call: call.value(),
            terminal_outputs: terminal_outputs
                .iter()
                .map(canonical_terminal_output)
                .collect(),
            terminal_refs,
            presentation: presentation.map(|boxed| *boxed),
        },
        TranscriptBody::TerminalOutput {
            record,
            output_line_count,
            first_error_line,
            detail_trimmed,
        } => CanonicalTranscriptBody::TerminalOutput {
            record: canonical_terminal_output(&record),
            output_line_count,
            first_error_line,
            detail_trimmed,
        },
        TranscriptBody::Plan { plan } => CanonicalTranscriptBody::Plan { plan },
        TranscriptBody::PlanProposal { proposal_id, plan } => {
            CanonicalTranscriptBody::PlanProposal { proposal_id, plan }
        }
        TranscriptBody::System { text } => CanonicalTranscriptBody::System { text },
    };
    CanonicalTranscriptItem {
        stable_id,
        position,
        latest_content_event_ordinal,
        created_at_ms,
        last_changed_at_ms,
        body,
    }
}

fn canonical_item_shared(item: &TranscriptItem) -> CanonicalTranscriptItem {
    let body = match &item.body {
        TranscriptBody::User { content } => CanonicalTranscriptBody::User {
            content: content.clone(),
        },
        TranscriptBody::Message { event } => CanonicalTranscriptBody::Message {
            event: event.clone(),
        },
        TranscriptBody::Agent { chunks, streaming } => CanonicalTranscriptBody::Agent {
            chunks: chunks.clone(),
            streaming: *streaming,
        },
        TranscriptBody::Thought { chunks, streaming } => CanonicalTranscriptBody::Thought {
            chunks: chunks.clone(),
            streaming: *streaming,
        },
        TranscriptBody::Tool {
            call,
            terminal_outputs,
            terminal_refs,
            presentation,
        } => CanonicalTranscriptBody::Tool {
            call: call.value(),
            terminal_outputs: terminal_outputs
                .iter()
                .map(canonical_terminal_output)
                .collect(),
            terminal_refs: terminal_refs.clone(),
            presentation: presentation.as_deref().cloned(),
        },
        TranscriptBody::TerminalOutput {
            record,
            output_line_count,
            first_error_line,
            detail_trimmed,
        } => CanonicalTranscriptBody::TerminalOutput {
            record: canonical_terminal_output(record),
            output_line_count: *output_line_count,
            first_error_line: first_error_line.clone(),
            detail_trimmed: *detail_trimmed,
        },
        TranscriptBody::Plan { plan } => CanonicalTranscriptBody::Plan { plan: plan.clone() },
        TranscriptBody::PlanProposal { proposal_id, plan } => {
            CanonicalTranscriptBody::PlanProposal {
                proposal_id: proposal_id.clone(),
                plan: plan.clone(),
            }
        }
        TranscriptBody::System { text } => CanonicalTranscriptBody::System { text: text.clone() },
    };
    CanonicalTranscriptItem {
        stable_id: item.stable_id.clone(),
        position: item.position,
        latest_content_event_ordinal: item.latest_content_event_ordinal,
        created_at_ms: item.created_at_ms,
        last_changed_at_ms: item.last_changed_at_ms,
        body,
    }
}

pub fn materialized_session_from_canonical(
    session_id: impl Into<String>,
    canonical: &CanonicalSessionSnapshot,
) -> Result<MaterializedSession> {
    let transcript = canonical
        .transcript
        .iter()
        .map(|item| Arc::new(materialized_transcript_item_from_canonical(item)))
        .collect();
    Ok(MaterializedSession {
        session_id: session_id.into(),
        applied_event_ordinal: canonical.event_frontier,
        applied_event_digest: canonical.event_frontier_digest.clone(),
        last_activity_at_ms: canonical.session.last_activity_at_ms,
        execution: match canonical.session.execution {
            CanonicalExecutionState::Idle => MaterializedExecutionState::Idle,
            CanonicalExecutionState::Running { started_at_ms } => {
                MaterializedExecutionState::Running { started_at_ms }
            }
            CanonicalExecutionState::Closing => MaterializedExecutionState::Closing,
            CanonicalExecutionState::Closed => MaterializedExecutionState::Closed,
        },
        session_title: canonical.session.session_title.clone(),
        configuration: canonical.session.configuration.clone(),
        transcript,
        queued_prompts: materialized_queued_prompts_from_canonical(&canonical.queued_prompts),
        pending_elicitations: Vec::new(),
        // Checkpoint archives carry neither turn nor command-result identity.
        active_turn: None,
        last_turn_outcome: None,
        last_command_result: None,
    })
}

pub fn materialized_transcript_item_from_canonical(
    item: &CanonicalTranscriptItem,
) -> TranscriptItem {
    let body = match &item.body {
        CanonicalTranscriptBody::User { content } => TranscriptBody::User {
            content: content.clone(),
        },
        CanonicalTranscriptBody::Message { event } => TranscriptBody::Message {
            event: event.clone(),
        },
        // Chunks stored before streamed text was merged on the way in
        // arrive one per token; collapse them as they come back.
        CanonicalTranscriptBody::Agent { chunks, streaming } => TranscriptBody::Agent {
            chunks: coalesced_chunks(chunks),
            streaming: *streaming,
        },
        CanonicalTranscriptBody::Thought { chunks, streaming } => TranscriptBody::Thought {
            chunks: coalesced_chunks(chunks),
            streaming: *streaming,
        },
        CanonicalTranscriptBody::Tool {
            call,
            terminal_outputs,
            terminal_refs,
            presentation,
        } => TranscriptBody::Tool {
            call: call.clone().into(),
            terminal_outputs: terminal_outputs
                .iter()
                .map(materialized_terminal_output)
                .collect(),
            terminal_refs: terminal_refs.clone(),
            presentation: presentation.clone().map(Box::new),
        },
        CanonicalTranscriptBody::TerminalOutput {
            record,
            output_line_count,
            first_error_line,
            detail_trimmed,
        } => TranscriptBody::TerminalOutput {
            record: materialized_terminal_output(record),
            output_line_count: *output_line_count,
            first_error_line: first_error_line.clone(),
            detail_trimmed: *detail_trimmed,
        },
        CanonicalTranscriptBody::Plan { plan } => TranscriptBody::Plan { plan: plan.clone() },
        CanonicalTranscriptBody::PlanProposal { proposal_id, plan } => {
            TranscriptBody::PlanProposal {
                proposal_id: proposal_id.clone(),
                plan: plan.clone(),
            }
        }
        CanonicalTranscriptBody::System { text } => TranscriptBody::System { text: text.clone() },
    };
    TranscriptItem {
        stable_id: item.stable_id.clone(),
        position: item.position,
        latest_content_event_ordinal: item.latest_content_event_ordinal,
        created_at_ms: item.created_at_ms,
        last_changed_at_ms: item.last_changed_at_ms,
        body,
    }
}

/// Project archived queued commands onto the durable queue shape. Kept apart
/// from the whole-projection build so a caller that only has to restore the
/// queue does not have to rebuild the transcript with it.
pub fn materialized_queued_prompts_from_canonical(
    queued_prompts: &[CanonicalQueuedPrompt],
) -> Vec<MaterializedQueuedPrompt> {
    queued_prompts
        .iter()
        .map(|prompt| MaterializedQueuedPrompt {
            command_id: prompt.command_id.clone(),
            kind: match &prompt.kind {
                CanonicalQueuedCommandKind::Prompt => QueuedCommandKind::Prompt,
                CanonicalQueuedCommandKind::SetConfig { key, value } => {
                    QueuedCommandKind::SetConfig {
                        key: key.clone(),
                        value: value.clone(),
                    }
                }
            },
            // As in `queued_command_content`, the projection keeps no payload
            // for a mailbox wake; the archive carries it only for the worker's
            // queue. A restored wake shows and starts as a live one does, and
            // the next checkpoint reads it from the worker again.
            content: if mj_core::continuation::carries_mailbox_wake(&prompt.command_id) {
                Vec::new()
            } else {
                prompt.content.clone()
            },
            queued_at_ms: prompt.queued_at_ms,
            accepted_ordinal: None,
        })
        .collect()
}

/// Clone stored ACP content chunks with runs of streamed text merged.
fn coalesced_chunks(chunks: &[Value]) -> Vec<Value> {
    let mut chunks = chunks.to_vec();
    coalesce_content_chunks(&mut chunks);
    chunks
}
