//! Whether a finished turn may be reported to the colocated parent directly.
//!
//! The decision is made inside the relay owner lock, immediately after the
//! completion transition ran every promotion it was going to run. A turn that
//! was followed by promoted work is not reportable: the daemon judges the
//! newer turn, and reporting the older one would deliver a stale report.

use super::*;

/// Append `text` to `target`, keeping at most `maximum` bytes from the start
/// at a character boundary. A report within the budget keeps its exact omitted
/// character count; a report beyond it is already degraded.
fn append_capped(target: &mut String, text: &str, maximum: usize) {
    let remaining = maximum.saturating_sub(target.len());
    if remaining == 0 || text.is_empty() {
        return;
    }
    let mut end = text.len().min(remaining);
    while end > 0 && !text.is_char_boundary(end) {
        end -= 1;
    }
    target.push_str(&text[..end]);
}

impl DurableRelay {
    /// Keep the running turn's span and last assistant message segment current.
    ///
    /// This mirrors the transcript projection: the turn starts at its
    /// `CommandStarted`, the steer event that moved it, or the harness turn's
    /// start; assistant chunks accumulate until the projection closes the
    /// agent stream.
    pub(super) fn observe_local_turn(&mut self, event: &RelayEvent) {
        // The snapshot already includes this event, so `active_prompt` names
        // the prompt running now, if any.
        let active_prompt = self
            .snapshot
            .active_prompt
            .as_ref()
            .map(|prompt| prompt.command_id.clone());
        self.observe_local_turn_with_active(event, active_prompt.as_deref());
    }

    /// The tracker update for one event, given the prompt in flight at that
    /// point in the stream. Replay passes its own tracked value because the
    /// final snapshot cannot describe each historical event.
    fn observe_local_turn_with_active(&mut self, event: &RelayEvent, active_prompt: Option<&str>) {
        use mj_core::relay::{RelayCommandKind, RelayCommandOutcome, RelayObservation};
        match &event.observation {
            RelayObservation::CommandStarted { command_id, .. }
                if active_prompt == Some(command_id.as_str()) =>
            {
                self.local_turn.reset_at(event.ordinal, command_id.clone());
                self.pending_local_finish = None;
            }
            // Codex announces a harness turn inside every ordinary prompt.
            // Only a start with no prompt in flight opens a turn of its own.
            RelayObservation::HarnessTurnStarted { .. } if active_prompt.is_none() => {
                self.local_turn.reset_at(
                    event.ordinal,
                    mj_core::continuation::harness_turn_id(event.ordinal),
                );
                self.pending_local_finish = None;
            }
            RelayObservation::CommandCompleted {
                outcome: RelayCommandOutcome::Steered { queued_command_id },
                ..
            } => {
                self.steer_local_turn(event.ordinal, queued_command_id);
                self.pending_local_finish = None;
            }
            RelayObservation::MailboxEventsDelivered {
                steering: Some(steering),
                ..
            } => {
                self.steer_local_turn(event.ordinal, &steering.queued_prompt_id);
                self.pending_local_finish = None;
            }
            RelayObservation::CommandCompleted {
                outcome: RelayCommandOutcome::Prompt { .. },
                ..
            } => self.local_turn.close_segment(),
            RelayObservation::CommandCompleted {
                outcome: RelayCommandOutcome::ContextCleared { .. },
                ..
            }
            | RelayObservation::SessionRestarted
            | RelayObservation::Closing
            | RelayObservation::Closed => {
                self.local_turn = LocalTurnReport::default();
                self.pending_local_finish = None;
            }
            RelayObservation::CommandRejected {
                command_id,
                command: RelayCommandKind::Prompt,
                ..
            }
            | RelayObservation::CommandInterrupted {
                command_id,
                command: RelayCommandKind::Prompt,
                ..
            } if local_turn_belongs_to(&self.local_turn, command_id) => {
                // A rejected or interrupted prompt's text belongs to no
                // reportable turn; never let it leak into a later one.
                self.local_turn = LocalTurnReport::default();
                self.pending_local_finish = None;
            }
            RelayObservation::HarnessTurnSettled { .. } => self.local_turn.close_segment(),
            RelayObservation::SessionUpdate { update } => match update.as_ref() {
                agent_client_protocol::v1::schema::SessionUpdate::AgentMessageChunk(chunk) => {
                    // A chunk naming a different explicit ACP message id
                    // starts a new transcript item, so the previous segment is
                    // complete. A chunk without an id continues the open
                    // segment.
                    if let Some(id) = chunk.message_id.as_ref().map(ToString::to_string)
                        && self.local_turn.segment_message_id.as_deref() != Some(id.as_str())
                    {
                        if !self.local_turn.segment.is_empty() {
                            self.local_turn.close_segment();
                        }
                        if !self.local_turn.seen_message_ids.insert(id.clone()) {
                            // The projection keeps updating the item this id
                            // opened earlier, so this segment is only a suffix
                            // of the message the parent will materialize.
                            self.local_turn.resumed_message_id = true;
                        }
                        self.local_turn.segment_message_id = Some(id);
                    }
                    let text = mj_core::transcript::content_block_text(&chunk.content)
                        .map_or_else(String::new, |text| {
                            mj_core::transcript::sanitize_terminal_text(&text)
                        });
                    append_capped(
                        &mut self.local_turn.segment,
                        &text,
                        mj_core::relay::RELAY_MAILBOX_BYTE_BUDGET,
                    );
                }
                agent_client_protocol::v1::schema::SessionUpdate::AgentThoughtChunk(_)
                | agent_client_protocol::v1::schema::SessionUpdate::ToolCall(_) => {
                    self.local_turn.close_segment();
                }
                _ => {}
            },
            _ => {}
        }
    }

    /// A steer moved the running turn to `queued_command_id` at `ordinal`.
    /// The projected turn starts at that event, and a message from before it
    /// belongs to no reported span.
    fn steer_local_turn(&mut self, ordinal: u64, queued_command_id: &str) {
        if self.local_turn.start_position.is_none() {
            return;
        }
        self.local_turn.segment.clear();
        self.local_turn.segment_message_id = None;
        self.local_turn.last_segment.clear();
        self.local_turn.start_position = Some(ordinal);
        self.local_turn.steered_command_id = Some(queued_command_id.to_owned());
    }

    /// Rebuild the tracker from the retained hot events after a restart. A
    /// turn whose start is no longer retained stays unreportable and defers
    /// to the daemon.
    ///
    /// The final snapshot describes only where the session ended up, so the
    /// prompt in flight is tracked across the replayed events: a Codex
    /// `HarnessTurnStarted` during that prompt is not an autonomous start.
    pub(super) fn rebuild_local_turn(&mut self) {
        use mj_core::relay::{RelayCommandKind, RelayCommandOutcome, RelayObservation};
        let events: Vec<RelayEvent> = self.hot_events.iter().cloned().collect();
        self.local_turn = LocalTurnReport::default();
        self.pending_local_finish = None;
        let mut prompt_commands: std::collections::BTreeSet<String> =
            std::collections::BTreeSet::new();
        let mut replayed_active_prompt: Option<String> = None;
        for event in &events {
            if let RelayObservation::CommandQueued {
                command_id,
                command,
                ..
            } = &event.observation
                && command.prompt_blocks().is_some()
            {
                prompt_commands.insert(command_id.clone());
            }
            // A prompt start makes its command the one in flight for this
            // event itself. Other events are tracked against what was already
            // running.
            if let RelayObservation::CommandStarted { command_id, .. } = &event.observation
                && prompt_commands.contains(command_id)
            {
                replayed_active_prompt = Some(command_id.clone());
            }
            self.observe_local_turn_with_active(event, replayed_active_prompt.as_deref());
            // Apply this event's effect to the prompt that continues after it.
            match &event.observation {
                RelayObservation::CommandCompleted {
                    outcome:
                        RelayCommandOutcome::Prompt { .. } | RelayCommandOutcome::ContextCleared { .. },
                    ..
                }
                | RelayObservation::SessionRestarted
                | RelayObservation::Closing
                | RelayObservation::Closed => replayed_active_prompt = None,
                RelayObservation::CommandRejected {
                    command_id,
                    command: RelayCommandKind::Prompt,
                    ..
                }
                | RelayObservation::CommandInterrupted {
                    command_id,
                    command: RelayCommandKind::Prompt,
                    ..
                } if replayed_active_prompt.as_deref() == Some(command_id.as_str()) => {
                    replayed_active_prompt = None;
                }
                _ => {}
            }
        }
    }

    pub(crate) fn set_handback_tool(&mut self, handback_tool: bool) {
        self.handback_tool = handback_tool;
    }

    #[cfg(unix)]
    pub(crate) fn review_open(&self) -> bool {
        self.snapshot.review_open
    }

    #[cfg(all(test, unix))]
    pub(crate) fn recorded_handbacks(&self) -> &[mj_core::subagent::SubagentHandback] {
        &self.snapshot.recorded_handbacks
    }

    #[cfg(all(test, unix))]
    pub(crate) fn locally_reported_finishes(&self) -> &[mj_core::subagent::LocalFinishReceipt] {
        &self.snapshot.locally_reported_finishes
    }

    /// Take the reportability decision computed by the latest completion
    /// transition. The caller holds the relay lock, so no dispatch can start a
    /// new turn between the computation and this take.
    #[cfg(any(unix, test))]
    pub(crate) fn take_reportable_local_finish(&mut self) -> Option<ReportableLocalFinish> {
        self.pending_local_finish.take()
    }

    /// The report a prompt completion may deliver locally, or `None` when the
    /// daemon must judge it.
    pub(super) fn prompt_local_finish(
        &mut self,
        command_id: &str,
        stop_reason: &str,
        diagnostic: Option<&mj_core::diagnostic::TurnDiagnostic>,
        work_facts: Option<mj_core::work_facts::WorkFacts>,
        completed_ordinal: u64,
    ) -> Option<ReportableLocalFinish> {
        let (start_position, steered_command_id) = {
            let turn = &self.local_turn;
            if turn.start_position.is_none() || !local_turn_belongs_to(turn, command_id) {
                return None;
            }
            (turn.start_position?, turn.steered_command_id.clone())
        };
        let finish = self.reportable_local_finish(
            start_position,
            completed_ordinal,
            command_id,
            steered_command_id.as_deref(),
            stop_reason,
            diagnostic,
            work_facts,
        );
        self.local_turn = LocalTurnReport::default();
        finish
    }

    /// The report an autonomous harness settle may deliver locally.
    pub(super) fn autonomous_local_finish(
        &mut self,
        start_ordinal: u64,
        stop_reason: &str,
        work_facts: Option<mj_core::work_facts::WorkFacts>,
        completed_ordinal: u64,
    ) -> Option<ReportableLocalFinish> {
        let command_id = mj_core::continuation::harness_turn_id(start_ordinal);
        // A replay after a worker restart only sees the retained hot events.
        // When this turn's start fell outside that window, the tracker never
        // observed it: the daemon owns the report, and a locally assembled one
        // would carry a span and message this process cannot prove.
        if self.local_turn.start_position != Some(start_ordinal)
            || !local_turn_belongs_to(&self.local_turn, &command_id)
        {
            self.local_turn = LocalTurnReport::default();
            return None;
        }
        let finish = self.reportable_local_finish(
            start_ordinal,
            completed_ordinal,
            &command_id,
            None,
            stop_reason,
            None,
            work_facts,
        );
        self.local_turn = LocalTurnReport::default();
        finish
    }

    #[allow(clippy::too_many_arguments)]
    fn reportable_local_finish(
        &self,
        start_position: u64,
        completed_ordinal: u64,
        command_id: &str,
        steered_command_id: Option<&str>,
        stop_reason: &str,
        diagnostic: Option<&mj_core::diagnostic::TurnDiagnostic>,
        work_facts: Option<mj_core::work_facts::WorkFacts>,
    ) -> Option<ReportableLocalFinish> {
        use mj_core::state::PromptCompletion;
        // Nothing may be running, queued or waiting: a promoted turn owns the
        // session now, and the daemon judges it.
        if self.snapshot.execution != RelayExecutionState::Idle
            || !self.snapshot.queued_prompts.is_empty()
            || self.snapshot.active_prompt.is_some()
            || self.snapshot.mailbox_hook_lease.is_some()
            || self.active_hook_lease.is_some()
            || self
                .snapshot
                .pending_mailbox_events
                .iter()
                .any(|event| event.wake)
            || self.snapshot.goal.running()
            || self.close_pending()
        {
            return None;
        }
        // A review open on the worker means the turn is waiting for a verdict,
        // not finished; the daemon settles it after the review.
        if self.snapshot.review_open {
            return None;
        }
        // Only a clean, normal end of turn is a completed report. A retry or
        // continuation that is already armed owns what happens next.
        if mj_core::state::classify_prompt_completion(stop_reason) != PromptCompletion::Finished
            || diagnostic.is_some()
            || self
                .snapshot
                .capacity_retry
                .as_ref()
                .is_some_and(|retry| !retry.submitted)
            || self.snapshot.retry_assessment.is_some()
            || self
                .snapshot
                .continuation
                .quota_recovery
                .as_ref()
                .is_some_and(|recovery| !recovery.submitted)
            // Kimi is about to open a notification turn answering a settled
            // task; the session is not finished yet.
            || !self.kimi_task_settlements_pending.is_empty()
        {
            return None;
        }
        let handback_message = self
            .snapshot
            .recorded_handbacks
            .iter()
            .rev()
            .find(|handback| {
                mj_core::subagent::report_answers(&handback.command_id, command_id)
                    || steered_command_id.is_some_and(|steered| {
                        mj_core::subagent::report_answers(&handback.command_id, steered)
                    })
            })
            .map(|handback| handback.message.clone());
        if self.handback_tool && handback_message.is_none() {
            // The daemon owes this turn a reminder (and maybe a hold follow-up).
            return None;
        }
        if handback_message.is_none() && self.local_turn.resumed_message_id {
            // The transcript's canonical item resumed, so this segment is a
            // suffix of it. The daemon reports the materialized message; a
            // recorded handback does not use `last_message()` and still
            // reports locally above.
            return None;
        }
        let last_assistant_message = self.local_turn.last_message();
        if mj_core::continuation::carries_mailbox_wake(command_id)
            && handback_message.is_none()
            && last_assistant_message.is_none()
        {
            // An empty wake turn defers so the daemon reports `mailbox_unanswered`.
            return None;
        }
        Some(ReportableLocalFinish {
            start_position,
            completed_ordinal,
            command_id: command_id.to_owned(),
            handback_message,
            last_assistant_message,
            work_facts: work_facts.unwrap_or_else(|| {
                mj_core::work_facts::WorkFacts::unavailable(
                    "the worker did not observe this turn's work",
                )
            }),
        })
    }
}

/// What a local handback recording attempt found under the relay lock.
#[cfg(unix)]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum LocalHandbackRecord {
    /// The report was journaled for this carried turn.
    Recorded,
    /// The carried turn already had a report; nothing was written.
    AlreadyDelivered,
    /// A review is open, so the daemon owns the handback.
    ReviewOpen,
}

impl RelayCell {
    /// Whether the worker's relay currently considers a review open.
    #[cfg(unix)]
    pub(crate) async fn review_open(&self) -> bool {
        self.try_read(|relay| relay.review_open())
            .await
            .unwrap_or(true)
    }

    /// Record a handback this worker delivered to its parent, deciding under
    /// one relay op whether the report may settle locally at all.
    ///
    /// `pending_review_requests` runs on the relay writer and must only take
    /// the queue lock, matching the global order (`relay` first, queue second)
    /// used by `enqueue_marked_at_origin_with`. Checking review-open here,
    /// atomically with the journal submit, closes the window in which a review
    /// could open between the check and the record.
    #[cfg(unix)]
    pub(crate) async fn record_local_handback(
        &self,
        command_id: &str,
        handback: mj_core::subagent::SubagentHandback,
        pending_review_requests: impl FnOnce() -> bool + Send + 'static,
    ) -> Result<LocalHandbackRecord> {
        let command_id = command_id.to_owned();
        self.write(move |relay| {
            if relay.snapshot.review_open || pending_review_requests() {
                return Ok(LocalHandbackRecord::ReviewOpen);
            }
            if relay.snapshot.recorded_handbacks.iter().any(|existing| {
                mj_core::subagent::report_answers(&existing.command_id, &handback.command_id)
            }) {
                return Ok(LocalHandbackRecord::AlreadyDelivered);
            }
            relay
                .submit_command(
                    &command_id,
                    RelayCommand::RecordLocalHandback {
                        handback: handback.clone(),
                    },
                )?
                .map_err(|error| anyhow!("record local handback: {error:?}"))?;
            Ok(LocalHandbackRecord::Recorded)
        })
        .await
    }

    /// Durably record that this worker delivered a completed turn's report
    /// straight to its parent.
    #[cfg(unix)]
    pub(crate) async fn record_local_finish(
        &self,
        command_id: &str,
        receipt: mj_core::subagent::LocalFinishReceipt,
    ) -> Result<()> {
        let command_id = command_id.to_owned();
        self.write(move |relay| {
            if relay
                .snapshot
                .locally_reported_finishes
                .iter()
                .any(|existing| existing.completed_ordinal == receipt.completed_ordinal)
            {
                return Ok(());
            }
            relay
                .submit_command(&command_id, RelayCommand::RecordLocalFinish { receipt })?
                .map_err(|error| anyhow!("record local finish: {error:?}"))?;
            Ok(())
        })
        .await
    }
}

#[cfg(test)]
mod hook_lease_tests {
    use super::*;

    #[test]
    fn reporting_blocks_steering_only_mailbox_hook_lease() {
        let temp = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(temp.path(), "reporting-lease", "test").unwrap();
        let reportable = |relay: &DurableRelay| {
            relay
                .reportable_local_finish(1, 2, "prompt", None, "end_turn", None, None)
                .is_some()
        };
        assert!(reportable(&relay));
        relay.active_hook_lease = Some(mj_core::relay::MailboxHookLease {
            lease_id: "steering-only".into(),
            events: Vec::new(),
            hook_event: "PostToolBatch".into(),
            expires_at_ms: i64::MAX,
            steering: Some(mj_core::relay::MailboxHookSteering {
                command_id: "steer".into(),
                active_prompt_id: "active".into(),
                queued_prompt_id: "queued".into(),
            }),
        });
        assert!(!reportable(&relay));
        relay.active_hook_lease = None;
        assert!(reportable(&relay));
    }
}
