use super::*;
use crate::acp::antigravity_tasks::{AntigravityRunStatus, AntigravitySnapshot};

#[derive(Default)]
pub(super) struct AntigravityWorkState {
    hook_epoch: u64,
    acp_epoch_active: bool,
    stale_step_indices: Option<BTreeSet<i64>>,
    summary_commit_gen: u64,
    summary_status: Option<AntigravityRunStatus>,
    summary_not_fully_idle: bool,
    summary_has_running_subagents: bool,
    summary_busy_started_at_ms: Option<i64>,
    last_summary_row_digest: Option<[u8; 32]>,
    last_pre_invocation_steps: Option<i64>,
    pending_stop_work: Option<PendingStopWork>,
    hook_idle_gen: Option<u64>,
    warned_missing_fully_idle: bool,
    harness_turn_saw_running: bool,
    pending_turn_settle: Option<String>,
    running_tasks: Vec<BackgroundCommand>,
    task_first_seen_ms: BTreeMap<i64, i64>,
}

struct PendingStopWork {
    started_at_ms: i64,
    /// Row already on disk at Stop time, if any.
    baseline_digest: Option<[u8; 32]>,
    /// NO_TOOL_CALL appends a step after PreInvocation's initial step count.
    min_step_count: Option<i64>,
    saw_busy: bool,
}

impl AntigravityWorkState {
    fn append_commands(&self, commands: &mut Vec<BackgroundCommand>, turn_in_flight: bool) {
        commands.extend(self.running_tasks.iter().cloned());
        if !self.running_tasks.is_empty() || !self.acp_epoch_active {
            return;
        }
        let summary_fresh = self.hook_idle_gen != Some(self.summary_commit_gen);
        let summary_running = self
            .summary_status
            .is_some_and(AntigravityRunStatus::is_active);
        let summary_reports_bg = summary_fresh
            && (((self.summary_not_fully_idle || summary_running) && !turn_in_flight)
                || self.summary_has_running_subagents);
        if self.pending_stop_work.is_some() || summary_reports_bg {
            let (id, command) = if self.summary_has_running_subagents {
                ("subagent", "Antigravity subagent running")
            } else if summary_fresh && summary_running && !turn_in_flight {
                ("turn", "Antigravity turn running")
            } else {
                ("pending", "Antigravity background task")
            };
            let started_at_ms = self
                .pending_stop_work
                .as_ref()
                .map(|pending| pending.started_at_ms)
                .or(self.summary_busy_started_at_ms)
                .expect("background evidence has a start time");
            commands.push(BackgroundCommand::antigravity(
                id,
                started_at_ms,
                command.into(),
            ));
        }
    }
}

fn background_task_id(kind: &str, provider_id: &str) -> String {
    format!("{kind}:{provider_id}")
}

/// One adapter task and the ACP session that owns its stop operation.
#[derive(Debug, Clone)]
pub(super) struct AirTaskEntry {
    pub(super) session_id: String,
    pub(super) task_id: String,
    pub(super) state: AirTaskState,
}

#[derive(Debug, Clone)]
pub(super) enum AirTaskState {
    Background(BackgroundCommand),
    /// Retain ended turn IDs as tombstones until the adapter restarts.
    Turn(Option<u64>),
    /// Adapter started after its prompt response, which ACP has not relayed yet.
    HeldTurn,
    /// The task ended, but its preceding prompt response is still in transit.
    HeldTurnEnded,
}

impl AirTaskEntry {
    pub(super) fn turn_ordinal(&self) -> Option<u64> {
        match self.state {
            AirTaskState::Turn(ordinal) => ordinal,
            _ => None,
        }
    }
    fn command(&self) -> Option<&BackgroundCommand> {
        match &self.state {
            AirTaskState::Background(command) => Some(command),
            _ => None,
        }
    }
}

fn air_task_key(session_id: &str, task_id: &str) -> String {
    format!("{}:{session_id}:{task_id}", session_id.len())
}

/// A Kimi native task together with the ACP launcher call it came from, so a
/// hosted terminal bound to that call is not listed as a second job.
#[derive(Debug, Clone)]
pub(super) struct KimiTaskEntry {
    command: BackgroundCommand,
    parent_tool_call_id: Option<String>,
}

#[derive(Debug, Clone)]
pub(super) struct KimiProvisionalTask {
    command: BackgroundCommand,
    native_task_id: Option<String>,
}

/// Whether this update is agent output, which is what reveals that the
/// harness is working. Everything else is session bookkeeping the harness
/// also sends while idle.
pub(super) fn is_agent_output(update: &SessionUpdate) -> bool {
    matches!(
        update,
        SessionUpdate::AgentMessageChunk(_)
            | SessionUpdate::AgentThoughtChunk(_)
            | SessionUpdate::ToolCall(_)
            | SessionUpdate::ToolCallUpdate(_)
            | SessionUpdate::Plan(_)
    )
}

/// How the Claude adapter begins the plain `agent_message_chunk` it publishes
/// when a user-requested stop ends a background task. The SDK injects nothing
/// into the model for that stop, so no model cycle and no result follow it.
/// Only the prefix is stable: the name that follows is whatever the adapter
/// currently calls the task, which later AIR progress messages can rename.
/// Checked against claude-agent-acp 0.81.0 `dist/async-tasks.js`
/// (`taskStopped`, via `noticeTranscriptText`) on 2026-09-22.
pub(super) const CLAUDE_STOP_ACKNOWLEDGEMENT_PREFIX: &str = "**Task stopped by user:** ";

/// Whether `text` is the adapter's stop acknowledgement. The adapter renders
/// the notice with `transcriptBlock` (`dist/session-notices.js`, claude-agent-acp
/// 0.102.0 and later): a blockquote paragraph with blank lines on both sides,
/// `"\n\n> **Task stopped by user:** <name>.\n\n"`, so the marker is not at
/// the start of the chunk. The bare form is what older adapters sent.
fn is_stop_acknowledgement_text(text: &str) -> bool {
    let text = text.trim_start();
    let text = text.strip_prefix("> ").unwrap_or(text);
    text.starts_with(CLAUDE_STOP_ACKNOWLEDGEMENT_PREFIX)
}

/// The text of an agent message chunk whose content is a single text block.
pub(super) fn agent_chunk_text(update: &SessionUpdate) -> Option<&str> {
    match update {
        SessionUpdate::AgentMessageChunk(chunk) => match &chunk.content {
            ContentBlock::Text(text) => Some(&text.text),
            _ => None,
        },
        _ => None,
    }
}

fn kimi_native_tool_call_id(tool_call_id: &str) -> &str {
    tool_call_id
        .rsplit_once(':')
        .map_or(tool_call_id, |(_, native)| native)
}

fn kimi_running_task_id(raw_output: Option<&serde_json::Value>) -> Option<&str> {
    let output = raw_output.and_then(|output| {
        output
            .as_str()
            .or_else(|| output.get("output").and_then(serde_json::Value::as_str))
    })?;
    let running = output.lines().any(|line| line.trim() == "status: running");
    if !running {
        return None;
    }
    output.lines().find_map(|line| {
        line.trim()
            .strip_prefix("task_id:")
            .map(str::trim)
            .filter(|task_id| !task_id.is_empty())
    })
}

fn kimi_agent_description(
    title: Option<&str>,
    raw_input: Option<&serde_json::Value>,
    task_id: Option<&str>,
) -> String {
    raw_input
        .and_then(|input| input.get("description"))
        .and_then(serde_json::Value::as_str)
        .filter(|description| !description.trim().is_empty())
        .or(title)
        .or(task_id)
        .unwrap_or("Kimi background agent")
        .to_owned()
}

#[cfg(unix)]
pub(crate) enum ReserveIdleAntigravityCheck {
    ProceedDirectly,
    RejectNow,
    RefuseSuspend(mj_core::relay::SuspendBusyReason),
    RefreshFirst,
}

impl DurableRelay {
    #[cfg(unix)]
    pub(crate) fn antigravity_needs_fast_poll(&self, last_synced_hook_epoch: Option<u64>) -> bool {
        let work = &self.antigravity_work;
        self.background_work == BackgroundWorkPolicy::AntigravityTasks
            && (last_synced_hook_epoch != Some(work.hook_epoch)
                || self.background_work_known != Some(true)
                || self.snapshot.active_prompt.is_some()
                || self.snapshot.autonomous_harness_turn().is_some()
                || !work.running_tasks.is_empty()
                || work.pending_stop_work.is_some()
                || work.pending_turn_settle.is_some()
                || (work.hook_idle_gen != Some(work.summary_commit_gen)
                    && (work.summary_not_fully_idle
                        || work
                            .summary_status
                            .is_some_and(AntigravityRunStatus::is_active)
                        || work.summary_has_running_subagents)))
    }

    #[cfg(unix)]
    pub(crate) fn has_handled_command(&self, command_id: &str) -> bool {
        self.snapshot.handled_commands.contains_key(command_id)
    }

    #[cfg(unix)]
    pub(crate) fn reserve_idle_antigravity_check(
        &self,
        command_id: &str,
        suspend: bool,
        preparation: Option<&HarnessPreparation>,
    ) -> ReserveIdleAntigravityCheck {
        if self.background_work != BackgroundWorkPolicy::AntigravityTasks
            || self.has_handled_command(command_id)
            || self.has_no_live_harness(preparation)
        {
            ReserveIdleAntigravityCheck::ProceedDirectly
        } else if suspend {
            match self.suspend_busy_reason(preparation) {
                Some(mj_core::relay::SuspendBusyReason::UnknownBackgroundWork) | None => {
                    ReserveIdleAntigravityCheck::RefreshFirst
                }
                Some(reason) => ReserveIdleAntigravityCheck::RefuseSuspend(reason),
            }
        } else if !self.active_monitors.is_empty()
            || !self.reviewer_admissions.is_empty()
            || !self
                .verdict_harness
                .is_some_and(|h| self.operational_state().safe_to_replace(h))
        {
            ReserveIdleAntigravityCheck::RejectNow
        } else {
            ReserveIdleAntigravityCheck::RefreshFirst
        }
    }

    /// Choose where commands the agent left running are read from.
    pub fn set_background_work_policy(&mut self, policy: BackgroundWorkPolicy) {
        self.background_work = policy;
        self.background_work_known = matches!(
            policy,
            BackgroundWorkPolicy::KimiTasks | BackgroundWorkPolicy::AntigravityTasks
        )
        .then_some(false);
    }

    /// Commands the agent left running with nothing waiting on them, oldest
    /// first.
    ///
    /// A hosted terminal only counts while nothing of ours is in flight: until
    /// then it is the turn's own work, not something left behind. AIR tasks
    /// count as soon as their adapter announces them.
    ///
    /// Kimi is the exception to the in-flight rule: it detaches a shell into
    /// one of our terminals and keeps working, so a terminal its native journal
    /// calls detached is listed mid-turn. That terminal then represents the
    /// job, and the Kimi task entry behind it is left out.
    pub(super) fn native_agent_count(&self) -> usize {
        self.snapshot
            .native_agents
            .values()
            .filter(|agent| agent.state == mj_core::native_agent::NativeAgentState::Running)
            .count()
    }

    pub(super) fn background_commands(&self) -> Vec<BackgroundCommand> {
        let turn_in_flight = self.turn_in_progress();
        let detached_terminals = self.detached_agent_terminals();
        let mut commands: Vec<BackgroundCommand> = self
            .active_agent_terminals
            .values()
            .filter(|terminal| {
                !turn_in_flight || detached_terminals.contains(terminal.terminal_id.as_str())
            })
            .map(|terminal| BackgroundCommand {
                id: background_task_id("terminal", &terminal.terminal_id),
                started_at_ms: terminal.started_at_ms,
                command: terminal.command.clone(),
                can_stop: true,
            })
            .collect();
        if self.background_work == BackgroundWorkPolicy::AirTasks {
            commands.extend(
                self.air_tasks
                    .values()
                    .filter_map(|entry| entry.command().cloned()),
            );
        }
        if self.background_work == BackgroundWorkPolicy::KimiTasks {
            commands.extend(
                self.kimi_background_tasks
                    .values()
                    .filter(|entry| {
                        self.bound_agent_terminal(entry.parent_tool_call_id.as_deref())
                            .is_none()
                    })
                    .map(|entry| entry.command.clone()),
            );
            commands.extend(
                self.kimi_provisional_tasks
                    .iter()
                    .filter(|(tool_call_id, _)| {
                        self.bound_agent_terminal(Some(tool_call_id)).is_none()
                    })
                    .map(|(_, task)| task.command.clone()),
            );
        }
        if self.background_work == BackgroundWorkPolicy::AntigravityTasks {
            self.antigravity_work
                .append_commands(&mut commands, turn_in_flight);
        }
        commands.sort_by(|left, right| {
            left.started_at_ms
                .cmp(&right.started_at_ms)
                .then_with(|| left.command.cmp(&right.command))
        });
        commands
    }

    /// The live hosted terminal an ACP launcher tool call embedded, if any.
    fn bound_agent_terminal(&self, tool_call_id: Option<&str>) -> Option<&str> {
        let tool_call_id = tool_call_id?;
        let terminal_id = self
            .agent_terminal_tool_calls
            .get(kimi_native_tool_call_id(tool_call_id))?;
        self.active_agent_terminals
            .contains_key(terminal_id)
            .then_some(terminal_id.as_str())
    }

    /// Terminals the agent explicitly detached, which stay listed mid-turn.
    /// Only Kimi reports this; every other policy yields an empty set.
    fn detached_agent_terminals(&self) -> BTreeSet<&str> {
        if self.background_work != BackgroundWorkPolicy::KimiTasks {
            return BTreeSet::new();
        }
        self.kimi_background_tasks
            .values()
            .filter_map(|entry| entry.parent_tool_call_id.as_deref())
            .chain(self.kimi_provisional_tasks.keys().map(String::as_str))
            .filter_map(|tool_call_id| self.bound_agent_terminal(Some(tool_call_id)))
            .collect()
    }

    /// Whether `update` is the terminal edge of the task that owns the open
    /// harness turn, which ends that turn (see `air_task_changed`).
    pub(super) fn air_update_settles_turn(
        &self,
        session_id: &str,
        update: &crate::acp::AirTaskUpdate,
    ) -> bool {
        use crate::acp::AirTaskUpdate;
        let AirTaskUpdate::Finished { task_id, .. } = update else {
            return false;
        };
        self.background_work == BackgroundWorkPolicy::AirTasks
            && !matches!(
                self.snapshot.execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            )
            && self
                .air_tasks
                .get(&air_task_key(session_id, task_id))
                .and_then(AirTaskEntry::turn_ordinal)
                .is_some_and(|ordinal| {
                    self.snapshot.active_prompt.is_none()
                        && self
                            .snapshot
                            .harness_turn
                            .is_some_and(|turn| turn.first_ordinal == ordinal)
                })
    }

    /// Apply AIR lifecycle changes at the single owner of live background work.
    pub fn air_task_changed(
        &mut self,
        session_id: String,
        update: crate::acp::AirTaskUpdate,
    ) -> Result<()> {
        self.flush_pending_text_chunk()?;
        use crate::acp::AirTaskUpdate;
        if self.background_work != BackgroundWorkPolicy::AirTasks
            || matches!(
                self.snapshot.execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            )
        {
            return Ok(());
        }
        let task_id = match &update {
            AirTaskUpdate::TurnSpawned { task_id, .. }
            | AirTaskUpdate::Spawned { task_id, .. }
            | AirTaskUpdate::Changed { task_id, .. }
            | AirTaskUpdate::Finished { task_id, .. } => task_id,
        };
        let key = air_task_key(&session_id, task_id);
        if let Some(AirTaskEntry { state, .. }) = self.air_tasks.get_mut(&key)
            && matches!(
                state,
                AirTaskState::Turn(_) | AirTaskState::HeldTurn | AirTaskState::HeldTurnEnded
            )
        {
            if let AirTaskUpdate::Finished {
                settled, failed, ..
            } = update
            {
                let ordinal = match state {
                    AirTaskState::Turn(ordinal) => ordinal.take(),
                    AirTaskState::HeldTurn | AirTaskState::HeldTurnEnded => {
                        *state = AirTaskState::HeldTurnEnded;
                        None
                    }
                    AirTaskState::Background(_) => {
                        unreachable!("turn classification checked above")
                    }
                };
                // The pinned bridge accounts for trailing idles (#1455).
                // The task identity owns completion, including after output.
                if let Some(ordinal) = ordinal
                    && self.snapshot.active_prompt.is_none()
                    && self
                        .snapshot
                        .harness_turn
                        .is_some_and(|turn| turn.first_ordinal == ordinal)
                {
                    let stop_reason = if failed {
                        crate::acp::drive::PROMPT_ERROR_STOP_REASON
                    } else if settled {
                        "end_turn"
                    } else {
                        "cancelled"
                    };
                    self.settle_harness_turn(Some("autonomous_task_ended".into()), stop_reason)?;
                }
            }
            return self.persist_activity_transition();
        }
        match update {
            AirTaskUpdate::TurnSpawned { task_id, replayed } => {
                let live_root = !replayed
                    && self.harness_turns == HarnessTurnPolicy::ClaudeAdapter
                    && self.snapshot.native_session_id.as_deref() == Some(session_id.as_str());
                let state = if live_root && self.snapshot.active_prompt.is_some() {
                    AirTaskState::HeldTurn
                } else {
                    if live_root {
                        self.open_harness_turn_if_allowed()?;
                    }
                    AirTaskState::Turn(if live_root {
                        self.snapshot.harness_turn.map(|turn| turn.first_ordinal)
                    } else {
                        None
                    })
                };
                self.air_tasks.insert(
                    key,
                    AirTaskEntry {
                        session_id,
                        task_id,
                        state,
                    },
                );
            }
            AirTaskUpdate::Spawned {
                task_id,
                description,
                can_stop,
            } => {
                let key = air_task_key(&session_id, &task_id);
                let started_at_ms = self
                    .air_tasks
                    .get(&key)
                    .and_then(AirTaskEntry::command)
                    .map_or_else(epoch_millis, |command| command.started_at_ms);
                self.air_tasks.insert(
                    key.clone(),
                    AirTaskEntry {
                        session_id,
                        task_id,
                        state: AirTaskState::Background(BackgroundCommand {
                            id: background_task_id("air", &key),
                            started_at_ms,
                            command: description,
                            can_stop,
                        }),
                    },
                );
            }
            AirTaskUpdate::Changed {
                task_id,
                description,
                can_stop,
            } => {
                if let Some(AirTaskEntry {
                    state: AirTaskState::Background(command),
                    ..
                }) = self.air_tasks.get_mut(&air_task_key(&session_id, &task_id))
                {
                    if let Some(description) = description {
                        command.command = description;
                    }
                    if let Some(can_stop) = can_stop {
                        command.can_stop = can_stop;
                    }
                }
            }
            AirTaskUpdate::Finished {
                task_id, settled, ..
            } => {
                let removed = self.air_tasks.remove(&air_task_key(&session_id, &task_id));
                if removed.is_some()
                    && settled
                    && self.harness_turns == HarnessTurnPolicy::ClaudeAdapter
                    && self.snapshot.native_agent_replay.is_none()
                {
                    self.note_task_settled();
                }
            }
        }
        self.persist_activity_transition()
    }

    pub(super) fn has_held_claude_turn(&self) -> bool {
        self.air_tasks.values().any(|entry| {
            matches!(
                entry.state,
                AirTaskState::HeldTurn | AirTaskState::HeldTurnEnded
            )
        })
    }

    /// Whether any harness has a successor turn held for the prompt boundary.
    pub(super) fn has_held_harness_turn(&self) -> bool {
        !self.kimi_held_native_turns.is_empty() || self.has_held_claude_turn()
    }

    /// Restore adapter order before queue promotion, under the relay's owner lock.
    pub(super) fn promote_held_harness_turn(&mut self) -> Result<()> {
        if self.snapshot.active_prompt.is_some() {
            return Ok(());
        }
        for entry in self.air_tasks.values_mut() {
            if matches!(entry.state, AirTaskState::HeldTurnEnded) {
                entry.state = AirTaskState::Turn(None);
            }
        }
        let key = self
            .air_tasks
            .iter()
            .find(|(_, entry)| matches!(entry.state, AirTaskState::HeldTurn))
            .map(|(key, _)| key.clone());
        if let Some(key) = key {
            self.open_harness_turn_if_allowed()?;
            if let Some(turn) = self.snapshot.harness_turn {
                self.air_tasks
                    .get_mut(&key)
                    .expect("held task exists")
                    .state = AirTaskState::Turn(Some(turn.first_ordinal));
            }
        }
        // Kimi's successor was observed while its prompt still owned the
        // boundary. The prompt's terminal event is now journaled, so opening
        // the successor here keeps the durable order Completion -> start and
        // holds queued work until the successor settles.
        if self.harness_turns == HarnessTurnPolicy::KimiNative {
            self.consume_kimi_prompt_turn();
            self.apply_held_kimi_turns()?;
        }
        Ok(())
    }

    /// Replace Kimi's native task level and reconcile ACP launch or query
    /// evidence against task and launcher identities retained by the wire.
    pub fn kimi_native_agents_changed(
        &mut self,
        agents: &BTreeMap<
            String,
            (
                crate::acp::KimiBackgroundTask,
                mj_core::native_agent::NativeAgentState,
            ),
        >,
    ) -> Result<()> {
        use mj_core::native_agent::{NativeAgentCapabilities, NativeAgentEvent};
        let missing: Vec<_> = self
            .snapshot
            .native_agents
            .iter()
            .filter(|(id, agent)| {
                !agents.contains_key(*id)
                    && agent.state == mj_core::native_agent::NativeAgentState::Running
            })
            .map(|(id, _)| id.clone())
            .collect();
        for session_id in missing {
            self.record_observation(RelayObservation::NativeAgent {
                event: NativeAgentEvent::State {
                    session_id,
                    state: mj_core::native_agent::NativeAgentState::Disconnected,
                },
            })?;
        }
        for (id, (task, state)) in agents {
            if !self.snapshot.native_agents.contains_key(id) {
                self.record_observation(RelayObservation::NativeAgent {
                    event: NativeAgentEvent::Spawned {
                        session_id: id.clone(),
                        parent_session_id: None,
                        name: task.description.clone(),
                        task: task.description.clone(),
                        capabilities: NativeAgentCapabilities::default(),
                    },
                })?;
            }
            if self
                .snapshot
                .native_agents
                .get(id)
                .is_some_and(|agent| agent.state != *state)
            {
                self.record_observation(RelayObservation::NativeAgent {
                    event: NativeAgentEvent::State {
                        session_id: id.clone(),
                        state: *state,
                    },
                })?;
            }
        }
        Ok(())
    }

    pub fn kimi_background_tasks_changed(
        &mut self,
        tasks: Vec<crate::acp::KimiBackgroundTask>,
        observed_tool_call_ids: BTreeSet<String>,
        observed_task_ids: BTreeSet<String>,
    ) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if self.background_work != BackgroundWorkPolicy::KimiTasks
            || matches!(
                self.snapshot.execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            )
        {
            return Ok(());
        }
        // Kimi answers a finishing background task with a turn of its own. The
        // first level of a scan is not evidence of a termination, so only a task
        // that was active in the previous level and is gone now counts. Agents
        // are included: Kimi notifies for both detached agents and processes.
        let active_task_ids: BTreeSet<String> =
            tasks.iter().map(|task| task.task_id.clone()).collect();
        // The monitor feeds native turns before the task level. A termination
        // whose notification turn was already applied in this scan is
        // answered, and counting it would arm a stale 60 s window.
        let answered = std::mem::take(&mut self.kimi_notification_tasks_this_scan);
        let counted = std::mem::take(&mut self.kimi_counted_task_terminations);
        let terminated_ids: Vec<String> = self
            .kimi_active_task_ids
            .difference(&active_task_ids)
            .filter(|task_id| !answered.contains(*task_id) && !counted.contains(*task_id))
            .cloned()
            .collect();
        let terminated = terminated_ids.len();
        self.kimi_active_task_ids = active_task_ids;
        if terminated > 0 && self.harness_turns == HarnessTurnPolicy::KimiNative {
            self.kimi_task_settlements_pending
                .extend(
                    terminated_ids
                        .into_iter()
                        .map(|task_id| KimiTaskSettlement {
                            task_id: Some(task_id),
                            deadline_ms: None,
                        }),
                );
            if self.snapshot.active_prompt.is_none() && self.snapshot.harness_turn.is_none() {
                // Nothing is running that could answer the terminations; open
                // their bounded gap until the notification turns arrive.
                self.refresh_kimi_task_window();
            }
        }
        self.kimi_observed_task_ids = observed_task_ids;
        self.kimi_observed_tool_ids = observed_tool_call_ids;
        self.kimi_provisional_tasks.retain(|tool_call_id, task| {
            !self
                .kimi_observed_tool_ids
                .contains(kimi_native_tool_call_id(tool_call_id))
                && !task
                    .native_task_id
                    .as_ref()
                    .is_some_and(|id| self.kimi_observed_task_ids.contains(id))
        });
        self.kimi_background_tasks = tasks
            .into_iter()
            .filter(|task| !task.is_agent)
            .map(|task| {
                (
                    task.task_id.clone(),
                    KimiTaskEntry {
                        command: BackgroundCommand {
                            id: background_task_id("kimi", &task.task_id),
                            started_at_ms: task.started_at_ms,
                            command: task.description,
                            can_stop: false,
                        },
                        parent_tool_call_id: task.parent_tool_call_id,
                    },
                )
            })
            .collect();
        self.background_work_known = Some(true);
        self.persist_activity_transition()
    }

    /// A failed Kimi scan cannot prove that the previous task level ended.
    pub fn kimi_background_tasks_unavailable(&mut self) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if self.background_work == BackgroundWorkPolicy::KimiTasks {
            self.background_work_known = Some(false);
            self.persist_activity_transition()?;
        }
        Ok(())
    }

    pub(super) fn forget_antigravity_state(&mut self) {
        let hook_epoch = self.antigravity_work.hook_epoch.wrapping_add(1);
        self.antigravity_work = AntigravityWorkState {
            hook_epoch,
            ..Default::default()
        };
        if self.background_work == BackgroundWorkPolicy::AntigravityTasks {
            self.background_work_known = Some(false);
        }
    }

    #[cfg(unix)]
    pub(crate) fn reset_antigravity_state(&mut self) -> Result<()> {
        self.forget_antigravity_state();
        self.persist_activity_transition()
    }

    pub(crate) fn matches_antigravity_conversation(&self, conversation_id: Option<&str>) -> bool {
        conversation_id
            .filter(|id| !id.is_empty())
            .is_some_and(|id| self.snapshot.native_session_id.as_deref() == Some(id))
    }

    pub(super) fn antigravity_prompt_started(&mut self) {
        self.antigravity_work.hook_epoch = self.antigravity_work.hook_epoch.wrapping_add(1);
        if self.harness_turns == HarnessTurnPolicy::Antigravity {
            let was_active = self.antigravity_work.acp_epoch_active;
            self.antigravity_work.acp_epoch_active = true;
            if !was_active {
                self.background_work_known = Some(false);
            }
        }
    }

    pub(super) fn antigravity_pre_invocation(
        &mut self,
        conversation_id: Option<&str>,
        initial_num_steps: Option<i64>,
    ) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if !self.matches_antigravity_conversation(conversation_id) {
            return Ok(());
        }
        let was_active = self.antigravity_work.acp_epoch_active;
        self.antigravity_work.acp_epoch_active = true;
        self.antigravity_work.hook_epoch = self.antigravity_work.hook_epoch.wrapping_add(1);
        if !was_active {
            self.background_work_known = Some(false);
        }
        self.antigravity_work.hook_idle_gen = None;
        if initial_num_steps.is_some() {
            self.antigravity_work.last_pre_invocation_steps = initial_num_steps;
        }
        if self.can_open_harness_turn() {
            self.antigravity_work.harness_turn_saw_running = false;
            self.antigravity_work.pending_turn_settle = None;
            self.open_harness_turn_if_allowed()?;
        }
        self.persist_activity_transition()
    }

    pub(super) fn antigravity_stop(
        &mut self,
        conversation_id: Option<&str>,
        fully_idle: Option<bool>,
        termination_reason: Option<&str>,
        observed_baseline_digest: Option<Option<[u8; 32]>>,
    ) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if (self.background_work != BackgroundWorkPolicy::AntigravityTasks
            && self.harness_turns != HarnessTurnPolicy::Antigravity)
            || !self.matches_antigravity_conversation(conversation_id)
        {
            return Ok(());
        }

        let work = &mut self.antigravity_work;
        work.hook_epoch = work.hook_epoch.wrapping_add(1);
        let was_active = work.acp_epoch_active;
        work.acp_epoch_active = true;
        if !was_active {
            self.background_work_known = Some(false);
        }
        if fully_idle == Some(true) {
            work.pending_stop_work = None;
            work.hook_idle_gen = Some(work.summary_commit_gen);
        } else {
            let min_step_count = if termination_reason == Some("NO_TOOL_CALL") {
                work.last_pre_invocation_steps.map(|n| n.saturating_add(1))
            } else {
                None
            };
            let started_at_ms = work
                .pending_stop_work
                .as_ref()
                .map_or_else(epoch_millis, |pending| pending.started_at_ms);
            work.pending_stop_work = Some(PendingStopWork {
                started_at_ms,
                baseline_digest: observed_baseline_digest.unwrap_or(work.last_summary_row_digest),
                min_step_count,
                saw_busy: false,
            });
            work.hook_idle_gen = None;
            if fully_idle.is_none() && !work.warned_missing_fully_idle {
                tracing::warn!(
                    session_id = %self.snapshot.session_id,
                    "Antigravity Stop hook omitted fullyIdle; treating background work as pending"
                );
                work.warned_missing_fully_idle = true;
            }
        }

        // This must publish under the relay lock before the hook is acknowledged
        // and ACP is free to finish the prompt.
        self.note_background_work()?;
        self.persist_activity_transition()?;
        if self.snapshot.active_prompt.is_none()
            && self.snapshot.autonomous_harness_turn().is_some()
        {
            let reason = match termination_reason {
                Some("USER_CANCELED") => "cancelled",
                Some("ERROR") => "error",
                _ => "end_turn",
            };
            self.antigravity_work.pending_turn_settle = Some(reason.into());
        }
        Ok(())
    }

    pub fn antigravity_hook_epoch(&self) -> u64 {
        self.antigravity_work.hook_epoch
    }

    pub fn antigravity_snapshot_changed(
        &mut self,
        snapshot: AntigravitySnapshot,
        scan_hook_epoch: u64,
    ) -> Result<bool> {
        self.flush_pending_text_chunk()?;
        if self.background_work != BackgroundWorkPolicy::AntigravityTasks {
            return Ok(true);
        }
        let work = &mut self.antigravity_work;
        if scan_hook_epoch != work.hook_epoch {
            return Ok(false);
        }
        work.summary_commit_gen += u64::from(snapshot.summary_commit_changed);
        work.last_summary_row_digest = snapshot.summary_row_digest;
        let indices: BTreeSet<_> = snapshot
            .running_tasks
            .iter()
            .map(|task| task.step_index)
            .collect();
        if !work.acp_epoch_active {
            self.background_work_known = Some(true);
            work.stale_step_indices.get_or_insert(indices);
            self.persist_activity_transition()?;
            return Ok(true);
        }
        self.background_work_known =
            Some(snapshot.summary.is_some() && snapshot.conversation_db_present);

        if let Some(stale) = &mut work.stale_step_indices {
            stale.retain(|index| indices.contains(index));
        }
        work.task_first_seen_ms
            .retain(|index, _| indices.contains(index));
        work.running_tasks.clear();
        for task in snapshot.running_tasks {
            if work
                .stale_step_indices
                .as_ref()
                .is_some_and(|stale| stale.contains(&task.step_index))
            {
                continue;
            }
            let first_seen = work
                .task_first_seen_ms
                .entry(task.step_index)
                .or_insert_with(epoch_millis);
            work.running_tasks.push(BackgroundCommand::antigravity(
                &task.id,
                task.started_at_ms.unwrap_or(*first_seen),
                task.command,
            ));
        }

        if let Some(summary) = &snapshot.summary {
            work.summary_status = Some(summary.status);
            work.summary_not_fully_idle = summary.not_fully_idle;
            work.summary_has_running_subagents = summary.has_running_subagents;
            if summary.not_fully_idle || summary.has_running_subagents || summary.status.is_active()
            {
                work.summary_busy_started_at_ms
                    .get_or_insert_with(epoch_millis);
            } else {
                work.summary_busy_started_at_ms = None;
            }
            if work
                .hook_idle_gen
                .is_some_and(|generation| work.summary_commit_gen > generation)
            {
                work.hook_idle_gen = None;
            }
            if self.snapshot.active_prompt.is_none()
                && self.snapshot.autonomous_harness_turn().is_some()
            {
                if summary.status.is_active() {
                    work.harness_turn_saw_running = true;
                } else if work.harness_turn_saw_running
                    && work.summary_status == Some(AntigravityRunStatus::Idle)
                    && work.pending_turn_settle.is_none()
                {
                    work.pending_turn_settle = Some("end_turn".into());
                }
            }
        }
        if let Some(pending) = &mut work.pending_stop_work {
            if !work.running_tasks.is_empty()
                || snapshot.summary.as_ref().is_some_and(|summary| {
                    summary.not_fully_idle
                        || summary.status.is_active()
                        || summary.has_running_subagents
                })
            {
                pending.saw_busy = true;
            } else if let Some(summary) = &snapshot.summary
                && snapshot.conversation_db_present
                && summary.status == AntigravityRunStatus::Idle
                && (pending.saw_busy
                    || (snapshot.summary_row_digest != pending.baseline_digest
                        && pending
                            .min_step_count
                            .is_none_or(|min| summary.step_count >= min)))
            {
                work.pending_stop_work = None;
            }
        }
        self.note_background_work()?;
        self.persist_activity_transition()?;
        Ok(true)
    }

    pub fn antigravity_tasks_unavailable(&mut self) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if self.background_work == BackgroundWorkPolicy::AntigravityTasks {
            self.background_work_known = Some(false);
            self.persist_activity_transition()?;
        }
        Ok(())
    }

    pub fn has_pending_antigravity_turn_settle(&self) -> bool {
        self.antigravity_work.pending_turn_settle.is_some()
    }

    // Read only by the Unix dispatcher's Antigravity tests.
    #[cfg(all(test, unix))]
    pub(crate) fn antigravity_turn_saw_running(&self) -> bool {
        self.antigravity_work.harness_turn_saw_running
    }

    pub fn settle_pending_antigravity_harness_turn(&mut self) -> Result<bool> {
        if self.worker_writes_held() {
            return Ok(false);
        }
        if let Some(reason) = self.antigravity_work.pending_turn_settle.take()
            && self.snapshot.active_prompt.is_none()
            && self.snapshot.autonomous_harness_turn().is_some()
        {
            self.settle_harness_turn(Some("antigravity".into()), &reason)?;
            self.antigravity_work.harness_turn_saw_running = false;
            return Ok(true);
        }
        Ok(false)
    }

    /// A background task the harness will answer with a turn of its own just
    /// settled. Until that turn opens, the session is not quiet.
    pub(super) fn note_task_settled(&mut self) {
        if self.snapshot.active_prompt.is_none() && self.snapshot.harness_turn.is_none() {
            self.task_settled_at_ms = Some(epoch_millis());
        }
    }

    /// Resolve a public task id only while it still names stoppable background
    /// work in this process.
    pub fn background_task_stop_target(
        &mut self,
        requested_id: &str,
    ) -> Result<BackgroundTaskStopTarget> {
        if let Some(child) = requested_id.strip_prefix("native-agent:") {
            let agent = self
                .snapshot
                .native_agents
                .get(child)
                .filter(|agent| {
                    agent.state == mj_core::native_agent::NativeAgentState::Running
                        && agent.capabilities.cancel
                })
                .ok_or_else(|| anyhow!("native agent is no longer cancellable"))?;
            return Ok(BackgroundTaskStopTarget::NativeAgent {
                session_id: agent.session_id.clone(),
            });
        }
        let command = self
            .background_commands()
            .into_iter()
            .find(|command| command.id == requested_id)
            .ok_or_else(|| anyhow!("background task is no longer running"))?;
        if !command.can_stop {
            bail!("this background task cannot be stopped by its agent");
        }
        if let Some((terminal_id, _)) = self
            .active_agent_terminals
            .iter()
            .find(|(id, _)| background_task_id("terminal", id) == requested_id)
        {
            return Ok(BackgroundTaskStopTarget::HostedTerminal {
                terminal_id: terminal_id.clone(),
            });
        }
        if let Some((key, entry)) = self.air_tasks.iter().find(|(_, entry)| {
            entry
                .command()
                .is_some_and(|command| command.id == requested_id)
        }) {
            if self.harness_turns == HarnessTurnPolicy::ClaudeAdapter {
                self.claude_pending_stops
                    .entry(entry.session_id.clone())
                    .or_default()
                    .insert(key.clone());
            }
            return Ok(BackgroundTaskStopTarget::AirAsyncTask {
                session_id: entry.session_id.clone(),
                task_id: entry.task_id.clone(),
            });
        }
        bail!("background task is no longer running")
    }

    /// Forget a Claude stop that never reached the adapter, so a later chunk
    /// with the acknowledgement prefix is not mistaken for an answer to it.
    pub fn claude_stop_not_sent(&mut self, session_id: &str, task_id: &str) {
        if let Some(pending) = self.claude_pending_stops.get_mut(session_id) {
            pending.remove(&air_task_key(session_id, task_id));
            if pending.is_empty() {
                self.claude_pending_stops.remove(session_id);
            }
        }
    }

    /// Whether this update is the adapter acknowledging a stop this process
    /// requested: a single text block with the acknowledgement prefix while a
    /// stop is pending. The adapter names no task id in the chunk and may
    /// have renamed the task since its spawn, so the pairing is
    /// by count, not by name.
    fn is_claude_stop_acknowledgement_for(
        &self,
        session_id: Option<&str>,
        update: &SessionUpdate,
    ) -> bool {
        self.harness_turns == HarnessTurnPolicy::ClaudeAdapter
            && session_id.is_some_and(|id| {
                self.claude_pending_stops
                    .get(id)
                    .is_some_and(|pending| !pending.is_empty())
            })
            && agent_chunk_text(update).is_some_and(is_stop_acknowledgement_text)
    }

    pub(super) fn is_claude_stop_acknowledgement(&self, update: &SessionUpdate) -> bool {
        self.is_claude_stop_acknowledgement_for(self.snapshot.native_session_id.as_deref(), update)
    }

    pub(super) fn consume_claude_stop_acknowledgement(
        &mut self,
        session_id: Option<&str>,
        update: &SessionUpdate,
    ) -> bool {
        if !self.is_claude_stop_acknowledgement_for(session_id, update) {
            return false;
        }
        let Some(session_id) = session_id else {
            return false;
        };
        let Some(pending) = self.claude_pending_stops.get_mut(session_id) else {
            return false;
        };
        let consumed = pending.pop_first().is_some();
        if pending.is_empty() {
            self.claude_pending_stops.remove(session_id);
        }
        consumed
    }

    pub fn agent_terminal_started(&mut self, terminal: ActiveAgentTerminal) -> Result<()> {
        anyhow::ensure!(!self.is_quiesced(), "relay session is quiescing");
        self.register_agent_terminal(terminal)?;
        Ok(())
    }

    fn register_agent_terminal(&mut self, terminal: ActiveAgentTerminal) -> Result<bool> {
        self.flush_pending_text_chunk()?;
        if self.closed_agent_terminals.contains(&terminal.terminal_id) {
            return Ok(false);
        }
        let id = terminal.terminal_id.clone();
        let previous = self.active_agent_terminals.insert(id.clone(), terminal);
        if let Err(error) = self.persist_activity_transition() {
            if let Some(previous) = previous {
                self.active_agent_terminals.insert(id, previous);
            } else {
                self.active_agent_terminals.remove(&id);
            }
            return Err(error);
        }
        Ok(true)
    }

    /// Apply the ordered card; the inventory was reserved before process spawn.
    #[cfg(unix)]
    pub(crate) fn admit_agent_terminal(&mut self, terminal: ActiveAgentTerminal) -> Result<()> {
        let id = terminal.terminal_id.clone();
        let command = terminal.command.clone();
        if self.register_agent_terminal(terminal)? {
            self.record_session_update(SessionUpdate::ToolCall(
                crate::acp::fallback_terminal_tool_call(&id, command),
            ))?;
        }
        Ok(())
    }

    #[cfg(unix)]
    pub(crate) fn agent_terminal_start_failed(&mut self, id: &str) -> Result<()> {
        use agent_client_protocol::v1::schema::{
            ToolCallStatus, ToolCallUpdate, ToolCallUpdateFields,
        };
        let settled =
            self.record_session_update(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                crate::acp::fallback_terminal_tool_call_id(id),
                ToolCallUpdateFields::new().status(ToolCallStatus::Failed),
            )));
        // A failed journal write must not retain a process that never existed.
        let released = self.agent_terminal_closed(id);
        self.service_live_baselines();
        match (settled, released) {
            (Err(error), Err(release)) => {
                Err(error.context(format!("withdrawing failed terminal: {release:#}")))
            }
            (Err(error), _) | (_, Err(error)) => Err(error),
            (Ok(_), Ok(())) => Ok(()),
        }
    }

    pub fn agent_terminal_closed(&mut self, terminal_id: &str) -> Result<()> {
        self.flush_pending_text_chunk()?;
        self.active_agent_terminals.remove(terminal_id);
        self.foreground_tools.retire_terminal(terminal_id);
        self.closed_agent_terminals.insert(terminal_id.to_owned());
        self.persist_activity_transition()
    }

    #[cfg(unix)]
    pub(crate) fn retire_agent_terminal_connection(&mut self, connection_id: &str) -> Result<()> {
        self.flush_pending_text_chunk()?;
        // IDs already carry the registry's connection identity. An old FIFO
        // retirement must preserve a replacement's synchronous reservations.
        for id in self
            .active_agent_terminals
            .keys()
            .filter(|id| crate::terminal::TerminalRegistry::owns_terminal(connection_id, id))
        {
            self.foreground_tools.retire_terminal(id);
        }
        self.active_agent_terminals
            .retain(|id, _| !crate::terminal::TerminalRegistry::owns_terminal(connection_id, id));
        self.closed_agent_terminals
            .retain(|id| !crate::terminal::TerminalRegistry::owns_terminal(connection_id, id));
        self.persist_activity_transition()
    }

    #[cfg(any(unix, test))]
    pub(crate) fn retire_harness_process_state(&mut self) -> Result<()> {
        self.forget_harness_processes();
        self.persist_activity_transition()
    }

    /// The harness that owned its processes is gone, and so is whatever it
    /// left running: a restart cannot poll a process it no longer has. Every
    /// piece of in-memory process state a harness reports is cleared here, so
    /// a restart and a closed terminal set cannot disagree about it.
    pub(super) fn forget_harness_processes(&mut self) {
        self.forget_antigravity_state();
        self.pending_native_resumes.clear();
        self.air_tasks.clear();
        self.claude_pending_stops.clear();
        self.task_settled_at_ms = None;
        self.kimi_background_tasks.clear();
        self.kimi_provisional_tasks.clear();
        self.kimi_observed_task_ids.clear();
        self.kimi_observed_tool_ids.clear();
        self.kimi_native_turn = None;
        self.kimi_held_native_turns.clear();
        self.kimi_task_settlements_pending.clear();
        self.kimi_notification_tasks_this_scan.clear();
        self.kimi_counted_task_terminations.clear();
        self.kimi_task_window_deadline_at_ms = None;
        self.kimi_active_task_ids.clear();
        self.agent_terminal_tool_calls.clear();
        self.foreground_tools.clear();
        if self.background_work == BackgroundWorkPolicy::KimiTasks {
            self.background_work_known = Some(false);
        }
    }

    /// Remember which hosted terminal a tool call embedded. Kimi launches a
    /// detached shell through a terminal of ours and reports the terminal id
    /// on the launcher card, which is the only link between the ACP card and
    /// the process its native journal later names.
    pub(super) fn track_agent_terminal_tool_call(&mut self, update: &SessionUpdate) {
        use agent_client_protocol::v1::schema::ToolCallContent;

        let (tool_call_id, content) = match update {
            SessionUpdate::ToolCall(call) => (call.tool_call_id.0.as_ref(), Some(&call.content)),
            SessionUpdate::ToolCallUpdate(call) => {
                (call.tool_call_id.0.as_ref(), call.fields.content.as_ref())
            }
            _ => return,
        };
        let Some(content) = content else {
            return;
        };
        for item in content {
            if let ToolCallContent::Terminal(terminal) = item {
                self.agent_terminal_tool_calls.insert(
                    kimi_native_tool_call_id(tool_call_id).to_owned(),
                    terminal.terminal_id.0.to_string(),
                );
            }
        }
    }

    /// Keep positive ACP evidence until Kimi's native journal proves which
    /// detached task the launcher created. Kimi completes the launcher card
    /// immediately, so a completed status is not a child-liveness boundary.
    pub(super) fn track_kimi_background_agent(&mut self, update: &SessionUpdate) {
        let (tool_call_id, title, status, raw_input, raw_output) = match update {
            SessionUpdate::ToolCall(call) => (
                call.tool_call_id.0.as_ref(),
                Some(call.title.as_str()),
                Some(call.status),
                call.raw_input.as_ref(),
                call.raw_output.as_ref(),
            ),
            SessionUpdate::ToolCallUpdate(call) => (
                call.tool_call_id.0.as_ref(),
                call.fields.title.as_deref(),
                call.fields.status,
                call.fields.raw_input.as_ref(),
                call.fields.raw_output.as_ref(),
            ),
            _ => return,
        };
        if status == Some(agent_client_protocol::v1::schema::ToolCallStatus::Failed) {
            self.kimi_provisional_tasks.remove(tool_call_id);
            return;
        }
        let task_id = kimi_running_task_id(raw_output);
        let explicit_background = raw_input
            .and_then(|input| input.get("run_in_background"))
            .and_then(serde_json::Value::as_bool)
            == Some(true);
        let background_title =
            title.is_some_and(|title| title.starts_with("Launching background "));
        if !explicit_background && !background_title && task_id.is_none() {
            return;
        }
        if self
            .kimi_observed_tool_ids
            .contains(kimi_native_tool_call_id(tool_call_id))
            || task_id.is_some_and(|id| self.kimi_observed_task_ids.contains(id))
        {
            self.kimi_provisional_tasks.remove(tool_call_id);
            return;
        }
        // Several TaskOutput/WaitFor calls may observe the same native task.
        // Keep one provisional entry until its lifecycle stream catches up.
        let mut started_at_ms = self.step_clock.started_at_ms().unwrap_or_else(epoch_millis);
        if let Some(id) = task_id {
            self.kimi_provisional_tasks.retain(|existing_call, task| {
                if task.native_task_id.as_deref() == Some(id) {
                    started_at_ms = started_at_ms.min(task.command.started_at_ms);
                    existing_call == tool_call_id
                } else {
                    true
                }
            });
        }
        let command = kimi_agent_description(title, raw_input, task_id);
        self.kimi_provisional_tasks
            .entry(tool_call_id.to_owned())
            .and_modify(|task| {
                task.command.command = command.clone();
                if let Some(id) = task_id {
                    task.native_task_id = Some(id.to_owned());
                }
            })
            .or_insert(KimiProvisionalTask {
                command: BackgroundCommand {
                    id: background_task_id("kimi-provisional", tool_call_id),
                    started_at_ms,
                    command,
                    can_stop: false,
                },
                native_task_id: task_id.map(str::to_owned),
            });
    }
}

/// Fixtures are applied as AIR spawn/terminal edges, never as a provider level.
#[cfg(test)]
pub(crate) struct AirTaskFixture {
    pub task_id: String,
    pub description: String,
}

#[cfg(test)]
impl DurableRelay {
    pub(crate) fn set_air_tasks(&mut self, tasks: Vec<AirTaskFixture>) -> Result<()> {
        self.flush_pending_text_chunk()?;
        use crate::acp::AirTaskUpdate;
        let ended: Vec<_> = self
            .air_tasks
            .values()
            .filter(|entry| {
                entry.session_id == "root"
                    && !tasks.iter().any(|task| task.task_id == entry.task_id)
            })
            .map(|entry| entry.task_id.clone())
            .collect();
        for task_id in ended {
            self.air_task_changed(
                "root".into(),
                AirTaskUpdate::Finished {
                    task_id,
                    settled: false,
                    failed: false,
                },
            )?;
        }
        for task in tasks {
            let can_stop = self
                .air_tasks
                .get(&air_task_key("root", &task.task_id))
                .and_then(AirTaskEntry::command)
                .is_some_and(|command| command.can_stop);
            self.air_task_changed(
                "root".into(),
                AirTaskUpdate::Spawned {
                    task_id: task.task_id,
                    description: task.description,
                    can_stop,
                },
            )?;
        }
        Ok(())
    }
}

#[cfg(test)]
impl DurableRelay {
    #[cfg(unix)]
    pub(crate) fn test_note_task_settled(&mut self) {
        self.note_task_settled();
    }

    pub(crate) fn apply_claude_task_fixture(
        &mut self,
        task_id: String,
        can_stop: bool,
        autonomous_turn: bool,
        settled: bool,
        replayed: bool,
    ) -> Result<()> {
        use crate::acp::AirTaskUpdate;
        let update = if autonomous_turn {
            AirTaskUpdate::TurnSpawned { task_id, replayed }
        } else if can_stop {
            AirTaskUpdate::Changed {
                task_id,
                description: None,
                can_stop: Some(true),
            }
        } else {
            AirTaskUpdate::Finished {
                task_id,
                settled,
                failed: false,
            }
        };
        let session = self
            .snapshot
            .native_session_id
            .clone()
            .unwrap_or_else(|| "root".into());
        self.air_task_changed(session, update)
    }
    pub(crate) fn turn_task_ordinal(&self, task_id: &str) -> Option<u64> {
        let session = self.snapshot.native_session_id.as_deref().unwrap_or("root");
        self.air_tasks
            .get(&air_task_key(session, task_id))
            .and_then(AirTaskEntry::turn_ordinal)
    }
}
