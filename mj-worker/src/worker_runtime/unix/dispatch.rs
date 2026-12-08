use super::*;
use std::collections::BTreeMap;
use tracing::instrument::WithSubscriber;

/// Serializes cheap Git ref probes and coalesces tool completions while one
/// is running. Its output is connection-only and never enters the journal.
struct RefMonitor {
    trigger: watch::Sender<u64>,
}

impl RefMonitor {
    fn start(root: PathBuf, relay: &Arc<RelayCell>) -> Self {
        let (trigger, mut requests) = watch::channel(0u64);
        let changes = relay.git_ref_changes.clone();
        let task = mj_core::runtime::spawn(async move {
            let mut previous = None;
            let mut first = true;
            let mut reported_first_completion = false;
            loop {
                if !first && requests.changed().await.is_err() {
                    break;
                }
                let requested = *requests.borrow_and_update();
                let path = root.clone();
                let result = mj_core::runtime::spawn_blocking(move || git_refs(&path)).await;
                match result {
                    Ok(Ok(current)) => {
                        // The initial probe can overlap the first tool call.
                        // Report that boundary once even when the probe saw
                        // the new refs before the tool completed.
                        let completion_seen = requested != 0 || *requests.borrow() != 0;
                        if previous.as_ref().is_some_and(|old| old != &current)
                            || (completion_seen && !reported_first_completion)
                        {
                            changes.send_modify(|value| *value = value.wrapping_add(1));
                        }
                        reported_first_completion |= completion_seen;
                        previous = Some(current);
                    }
                    Ok(Err(error)) => tracing::warn!(error = %error, "git ref observation failed"),
                    Err(error) => tracing::warn!(%error, "git ref observation task stopped"),
                }
                first = false;
            }
        });
        mj_core::runtime::spawn(async move {
            if let Err(error) = task.await {
                tracing::warn!(%error, "git ref monitor stopped unexpectedly");
            }
        });
        Self { trigger }
    }

    fn tool_finished(&self) {
        self.trigger
            .send_modify(|value| *value = value.wrapping_add(1));
    }
}

fn git_refs(root: &std::path::Path) -> Result<Vec<(i32, Vec<u8>)>> {
    use mj_checkpoint::archive::{GitCommand, GitCommandRunner, SystemGit};
    let mut result = Vec::new();
    for args in [
        &["symbolic-ref", "-q", "HEAD"][..],
        &["rev-parse", "--verify", "-q", "HEAD"][..],
        &["for-each-ref", "--format=%(refname) %(objectname)"][..],
    ] {
        let command = GitCommand {
            arguments: args.iter().map(Into::into).collect(),
            ..Default::default()
        };
        let output = SystemGit.run(root, &command)?;
        if output.status != 0 && !(args[0] != "for-each-ref" && output.status == 1) {
            anyhow::bail!(
                "git {} failed: {}",
                args[0],
                String::from_utf8_lossy(&output.stderr)
            );
        }
        result.push((output.status, output.stdout));
    }
    Ok(result)
}

fn tool_call_finished(event: &RuntimeEvent) -> bool {
    use agent_client_protocol::v1::schema::{SessionUpdate, ToolCallStatus};
    let RuntimeEvent::SessionUpdate { update } = event else {
        return false;
    };
    if !matches!(
        update
            .get("sessionUpdate")
            .and_then(serde_json::Value::as_str),
        Some("tool_call" | "tool_call_update")
    ) {
        return false;
    }
    let Ok(update) = serde_json::from_value::<SessionUpdate>(update.clone()) else {
        return false;
    };
    match update {
        SessionUpdate::ToolCall(call) => matches!(
            call.status,
            ToolCallStatus::Completed | ToolCallStatus::Failed
        ),
        SessionUpdate::ToolCallUpdate(call) => matches!(
            call.fields.status,
            Some(ToolCallStatus::Completed | ToolCallStatus::Failed)
        ),
        _ => false,
    }
}

/// What recording one runtime event decided: whether the worker must stop,
/// and the turn (if any) that may report itself to a colocated parent.
#[derive(Debug, Default)]
pub(crate) struct RecordedRuntimeEvent {
    stopped: bool,
    reportable: Option<crate::relay::ReportableLocalFinish>,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum SessionConfiguration {
    Opening,
    OpeningReload,
    Ready,
    Reopening,
}

impl SessionConfiguration {
    fn is_ready(self) -> bool {
        self == Self::Ready
    }
}

/// Only the coordinator accepts readiness or expiry. A ready bridge removes
/// its timer; a restart arms a new one, and expiry ends the worker with a
/// typed startup failure.
#[derive(Clone)]
pub(super) struct HarnessStartup {
    deadline: Option<tokio::time::Instant>,
    phase: StartupPhase,
}

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum StartupPhase {
    Launching,
    Initialized,
    Opened,
}

impl HarnessStartup {
    pub(super) fn new() -> Self {
        Self {
            deadline: Some(
                tokio::time::Instant::now() + mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT,
            ),
            phase: StartupPhase::Launching,
        }
    }

    fn observe_event(&mut self, restarting: bool, phase: Option<StartupPhase>, ready: bool) {
        // The ACP runtime serializes bridge retirement, restart, and milestones
        // on one event stream. A restart begins the next launch's sequence.
        if restarting {
            *self = Self::new();
        } else if self.deadline.is_some()
            && let Some(phase) = phase
            && phase > self.phase
        {
            self.phase = phase;
            self.deadline =
                Some(tokio::time::Instant::now() + mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT);
        }
        if ready {
            self.deadline = None;
        }
    }
}

#[derive(Default)]
pub(super) struct TaskMonitors {
    pub(super) util_mcp: Option<super::super::util_mcp::UtilMcpController>,
    pub(super) project_memory: ProjectMemoryEndpoint,
    ref_monitor: Option<RefMonitor>,
    kimi: Option<KimiTaskMonitor>,
    antigravity: Option<AntigravityTaskMonitor>,
}

impl TaskMonitors {
    pub(super) fn watch_git_refs(&mut self, root: PathBuf, relay: &Arc<RelayCell>) {
        self.ref_monitor = Some(RefMonitor::start(root, relay));
    }

    pub(super) fn new(
        harness: HarnessKind,
        credentials: &std::result::Result<CredentialEndpoint, String>,
    ) -> Self {
        let home = || {
            credentials
                .as_ref()
                .map(|endpoint| endpoint.home.clone())
                .map_err(Clone::clone)
        };
        match harness {
            HarnessKind::Kimi => Self {
                kimi: Some(KimiTaskMonitor::new(home())),
                antigravity: None,
                util_mcp: None,
                project_memory: ProjectMemoryEndpoint::default(),
                ref_monitor: None,
            },
            HarnessKind::Antigravity => Self {
                kimi: None,
                antigravity: Some(AntigravityTaskMonitor::new(home())),
                util_mcp: None,
                project_memory: ProjectMemoryEndpoint::default(),
                ref_monitor: None,
            },
            _ => Self::default(),
        }
    }

    async fn prepare_event(
        &mut self,
        relay: &Arc<RelayCell>,
        event: &mut RuntimeEvent,
    ) -> Result<()> {
        prepare_kimi_runtime_event(&mut self.kimi, relay, event).await?;
        prepare_antigravity_runtime_event(&mut self.antigravity, relay, event).await
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn run_relay_coordinator_with_shells(
    relay: Arc<RelayCell>,
    events: crate::runtime_event_channel::RuntimeEventReceiver,
    dispatch_wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
    user_shells: crate::user_shell::UserShellRegistry,
    task_monitors: TaskMonitors,
    capture: Option<crate::work_facts::WorkObserver>,
    startup: HarnessStartup,
    antigravity_refresh: Option<mpsc::Receiver<oneshot::Sender<Option<u64>>>>,
    subagents: Option<crate::worker_runtime::subagents::SubagentEndpoint>,
    quiesce: Option<mpsc::UnboundedReceiver<QuiesceRequest>>,
    acp_exited: CancellationToken,
) -> Result<Option<mj_core::worker_suspend::SuspendRequest>> {
    let verdict = crate::acp::verdict_client::VerdictClient::resolve(None).await;
    run_relay_coordinator_with_quiesce(
        relay,
        events,
        dispatch_wakes,
        commands,
        user_shells,
        task_monitors,
        verdict,
        capture,
        Some(startup),
        antigravity_refresh,
        subagents,
        quiesce,
        acp_exited,
    )
    .await
}

// The coordinator owns one handle to each thing it serves; a struct of them
// would only rename the arguments.
#[cfg(all(test, unix))]
#[allow(clippy::too_many_arguments)]
pub(crate) async fn run_relay_coordinator_with_verdict(
    relay: Arc<RelayCell>,
    events: mpsc::Receiver<RuntimeEvent>,
    dispatch_wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
    user_shells: crate::user_shell::UserShellRegistry,
    kimi_tasks: Option<KimiTaskMonitor>,
    verdict: Option<crate::acp::verdict_client::VerdictClient>,
    capture: Option<crate::work_facts::WorkObserver>,
) -> Result<()> {
    run_relay_coordinator_with_quiesce(
        relay,
        events.into(),
        dispatch_wakes,
        commands,
        user_shells,
        TaskMonitors {
            kimi: kimi_tasks,
            ..TaskMonitors::default()
        },
        verdict,
        capture,
        None,
        None,
        None,
        None,
        CancellationToken::new(),
    )
    .await
    .map(|_| ())
}

#[cfg(all(test, unix))]
#[allow(clippy::too_many_arguments)]
async fn run_relay_coordinator(
    relay: Arc<RelayCell>,
    events: mpsc::Receiver<RuntimeEvent>,
    dispatch_wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
    user_shells: crate::user_shell::UserShellRegistry,
    task_monitors: TaskMonitors,
    verdict: Option<crate::acp::verdict_client::VerdictClient>,
    capture: Option<crate::work_facts::WorkObserver>,
    startup: Option<HarnessStartup>,
    antigravity_refresh: Option<mpsc::Receiver<oneshot::Sender<Option<u64>>>>,
    subagents: Option<crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<()> {
    run_relay_coordinator_with_quiesce(
        relay,
        events.into(),
        dispatch_wakes,
        commands,
        user_shells,
        task_monitors,
        verdict,
        capture,
        startup,
        antigravity_refresh,
        subagents,
        None,
        CancellationToken::new(),
    )
    .await
    .map(|_| ())
}

#[allow(clippy::too_many_arguments)]
pub(super) fn run_relay_coordinator_with_quiesce(
    relay: Arc<RelayCell>,
    mut events: crate::runtime_event_channel::RuntimeEventReceiver,
    mut dispatch_wakes: mpsc::Receiver<()>,
    commands: mpsc::Sender<CommandRequest>,
    mut user_shells: crate::user_shell::UserShellRegistry,
    mut task_monitors: TaskMonitors,
    verdict: Option<crate::acp::verdict_client::VerdictClient>,
    capture: Option<crate::work_facts::WorkObserver>,
    mut startup: Option<HarnessStartup>,
    mut antigravity_refresh: Option<mpsc::Receiver<oneshot::Sender<Option<u64>>>>,
    subagents: Option<crate::worker_runtime::subagents::SubagentEndpoint>,
    mut quiesce: Option<mpsc::UnboundedReceiver<QuiesceRequest>>,
    acp_exited: CancellationToken,
) -> impl std::future::Future<Output = Result<Option<mj_core::worker_suspend::SuspendRequest>>> + Send
{
    let mutation_gate = relay.mutation_gate.clone();
    // Capturing a turn's work facts makes this future large. Keep its state
    // on the heap rather than embedding it in every startup/capture wrapper;
    // the added expiry drain otherwise overflowed cancellation-test stacks.
    Box::pin(async move {
        let log = relay
            .read(|state| state.turn_context().decision_log())
            .await;
        let verdict = verdict.map(|client| client.with_log(log));
        let handback_client = verdict.clone();
        let classifies = relay
            .write(move |state| {
                state.handback_verdict_client = handback_client;
                state.classifies_turns()
            })
            .await;
        let verdict = classifies.then_some(verdict).flatten();
        let mut verdict_tasks = tokio::task::JoinSet::new();
        let mut locator_tasks = tokio::task::JoinSet::new();
        let mut locator_completions = BTreeMap::new();
        let mut verdict_generation = None;
        let mut verdict_poll = tokio::time::interval(std::time::Duration::from_secs(1));
        verdict_poll.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let mut in_flight = BTreeMap::new();
        let mut session_configuration = SessionConfiguration::Opening;
        let mut kimi_poll = tokio::time::interval(KIMI_TASK_POLL_INTERVAL);
        kimi_poll.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let mut antigravity_poll = tokio::time::interval(ANTIGRAVITY_TASK_POLL_INTERVAL);
        antigravity_poll.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let mut login_reads = tokio::task::JoinSet::new();
        let initial_login = relay
            .read(|state| {
                state
                    .authentication_login_path
                    .clone()
                    .map(|path| (state.login_identity.snapshot().0, path))
            })
            .await;
        if let Some((revision, path)) = initial_login {
            login_reads.spawn(
                async move {
                    (
                        revision,
                        crate::acp::read_claude_login_fingerprint(path).await,
                    )
                }
                .with_current_subscriber(),
            );
        }
        // Highest relay ordinal whose preceding ACP runtime events have already
        // been drained into the relay. Kept monotonic across coordinator
        // iterations so a checkpoint whose wake already drained its prefix
        // claims as soon as blocking work finishes even under a live event flood.
        let mut checkpoint_watermark: u64 = 0;
        recover_authentication(&relay).await?;
        dispatch_pending_async(
            &mut checkpoint_watermark,
            &events,
            &relay,
            &commands,
            &mut in_flight,
            session_configuration.is_ready(),
            &mut user_shells,
        )
        .await?;
        let mut wakes_open = true;
        // Preserves a dispatch wake consumed during work capture so the
        // coordinator's wake arm still runs and advances `checkpoint_watermark`.
        let mut wake_pending = false;
        // A monotonic deadline keeps unrelated events and wall-clock changes from
        // restarting the wait. Only the persisted wall deadline crosses restarts.
        let mut capacity_timer: Option<(i64, tokio::time::Instant)> = None;
        let mut mailbox_lease_timer: Option<(i64, tokio::time::Instant)> = None;
        // A stop applied to a turn Claude Code started on its own, keyed by that
        // turn's first ordinal, and when to end the turn if nothing answers it.
        let mut stop_timer: Option<(u64, tokio::time::Instant)> = None;
        loop {
            let startup_deadline = startup.as_ref().and_then(|startup| startup.deadline);
            // While a checkpoint barrier holds its cut, or a Close has sealed the
            // relay at one, the worker writes nothing of its own: the classifier's
            // answer, its assessment bookkeeping and the retry and stop timers all
            // wait. A barrier ends through a relay request or a disconnect, and
            // both wake this loop, so the branches below open again then.
            // The open deadline waits only for a held cut: a pending Close is
            // claimed only once the session is configured, so waiting for it
            // would wait forever on a harness that never opens.
            let (held, cut_held) = relay
                .read(|relay| {
                    let cut_held = relay.worker_writes_held();
                    (cut_held || relay.close_pending(), cut_held)
                })
                .await;
            if held && let Some(monitor) = task_monitors.antigravity.as_mut() {
                monitor.fail_idle_waiters();
            }
            if !cut_held
                && relay
                    .read(|relay| relay.has_pending_antigravity_turn_settle())
                    .await
            {
                let mut capturing = capture.as_ref().map(|observer| Capture {
                    observer,
                    wakes: &mut dispatch_wakes,
                    wake_pending: &mut wake_pending,
                });
                if Box::pin(settle_antigravity_turn(
                    &relay,
                    &mut in_flight,
                    &mut events,
                    &mut session_configuration,
                    &mut user_shells,
                    &mut task_monitors,
                    capturing.as_mut(),
                    startup.as_mut(),
                    subagents.as_ref(),
                ))
                .await?
                {
                    verdict_tasks.shutdown().await;
                    return Ok(None);
                }
                recover_authentication(&relay).await?;
                dispatch_pending_async(
                    &mut checkpoint_watermark,
                    &events,
                    &relay,
                    &commands,
                    &mut in_flight,
                    session_configuration.is_ready(),
                    &mut user_shells,
                )
                .await?;
                continue;
            }
            if !held {
                relay
                    .write(|state| {
                        if state.classifies_turns() {
                            state.prepare_pending_assessment()?;
                        }
                        Ok::<_, anyhow::Error>(())
                    })
                    .await?;
            }
            let invalidated_generation = if let Some(generation) = verdict_generation {
                (!relay
                    .read(move |state| state.replied_verdict_is_current(generation))
                    .await)
                    .then_some(generation)
            } else {
                None
            };
            if let Some(generation) = invalidated_generation {
                let session = relay.read(|state| state.turn_context().session_id()).await;
                tracing::info!(target: "mj_jev", generation, phase = "replied",
                %session, reason = "evidence_or_lifecycle_changed", outcome = "cancelled", "Jev request invalidated");
                verdict_tasks.abort_all();
                verdict_generation = None;
            }
            let pending = relay
                .write(move |state| {
                    if !held && state.classifies_turns() {
                        state
                            .pending_replied_verdict()
                            .map(|pending| (pending, state.glide_runtime()))
                    } else {
                        None
                    }
                })
                .await;
            if let Some(((generation, evidence, assessment), (facts, native))) = pending {
                if let Some(client) = verdict.clone() {
                    verdict_tasks.abort_all();
                    verdict_generation = Some(generation);
                    let session = relay.read(|state| state.turn_context().session_id()).await;
                    verdict_tasks.spawn(
                        async move {
                            let (attempt, answer) = client
                                .ask_glide_logged(&session, generation, &evidence, &facts, native)
                                .await;
                            (generation, assessment, attempt, answer)
                        }
                        .with_current_subscriber(),
                    );
                } else {
                    let session = relay
                        .write(move |relay| {
                            relay.fail_turn_assessment(generation, "classifier_unavailable")?;
                            Ok::<_, anyhow::Error>(relay.turn_context().session_id())
                        })
                        .await?;
                    tracing::info!(target: "mj_jev", generation, phase = "replied", outcome = "skipped",
                    %session, reason = "classifier_unavailable", "Jev classification skipped");
                }
            }
            let (capacity_deadline, mailbox_lease_deadline, text_deadline, unanswered_stop) = relay
                .read(|relay| {
                    (
                        relay.capacity_retry_deadline(),
                        relay.mailbox_hook_lease_deadline(),
                        relay.pending_text_chunk_deadline(),
                        relay.unanswered_harness_turn_stop(),
                    )
                })
                .await;
            if capacity_timer.map(|(deadline, _)| deadline) != capacity_deadline {
                capacity_timer = capacity_deadline.map(|deadline| {
                    let remaining = deadline
                        .saturating_sub(mj_core::clock::epoch_millis())
                        .max(0) as u64;
                    (
                        deadline,
                        tokio::time::Instant::now() + std::time::Duration::from_millis(remaining),
                    )
                });
            }
            let wake_at = capacity_timer.map_or_else(tokio::time::Instant::now, |(_, wake)| wake);
            if mailbox_lease_timer.map(|(deadline, _)| deadline) != mailbox_lease_deadline {
                mailbox_lease_timer = mailbox_lease_deadline.map(|deadline| {
                    let remaining = deadline
                        .saturating_sub(mj_core::clock::epoch_millis())
                        .max(0) as u64;
                    (
                        deadline,
                        tokio::time::Instant::now() + std::time::Duration::from_millis(remaining),
                    )
                });
            }
            let mailbox_lease_wake_at =
                mailbox_lease_timer.map_or_else(tokio::time::Instant::now, |(_, wake)| wake);
            let text_wake_at = text_deadline
                .map(tokio::time::Instant::from_std)
                .unwrap_or_else(tokio::time::Instant::now);
            if stop_timer.map(|(turn, _)| turn) != unanswered_stop {
                stop_timer = unanswered_stop.map(|turn| {
                    (
                        turn,
                        tokio::time::Instant::now() + crate::relay::HARNESS_TURN_STOP_GRACE,
                    )
                });
            }
            let stop_at = stop_timer.map_or_else(tokio::time::Instant::now, |(_, wake)| wake);
            tokio::select! {
                biased;
                () = acp_exited.cancelled() => {
                    let queued = events.len();
                    let mut capturing = capture.as_ref().map(|observer| Capture {
                        observer, wakes: &mut dispatch_wakes, wake_pending: &mut wake_pending,
                    });
                    let stopped = record_queued_runtime_events(
                        &relay, &mut in_flight, &mut events, &mut session_configuration,
                        &mut user_shells, &mut task_monitors, queued, capturing.as_mut(),
                        startup.as_mut(), subagents.as_ref(),
                    ).await?;
                    if !stopped {
                        interrupt_in_flight(&relay, &mut in_flight, "ACP runtime stopped before the command completed").await?;
                    }
                    verdict_tasks.shutdown().await;
                    return Ok(None);
                }
                request = async { quiesce.as_mut().expect("guarded quiesce receiver").recv().await }, if quiesce.is_some() && !acp_exited.is_cancelled() => {
                    let Some(mut request) = request else { quiesce = None; continue; };
                    if request.reply.is_closed() { continue; }
                    let gate = events.gate.clone().expect("quiescence requires a tracked runtime-event channel");
                    let mut drain = crate::runtime_event_channel::RuntimeEventDrainGuard::new(gate.clone());
                    loop {
                        let queued = events.len();
                        let mut capturing = capture.as_ref().map(|observer| Capture {
                            observer, wakes: &mut dispatch_wakes, wake_pending: &mut wake_pending,
                        });
                        if record_queued_runtime_events(
                            &relay, &mut in_flight, &mut events, &mut session_configuration,
                            &mut user_shells, &mut task_monitors, queued, capturing.as_mut(),
                            startup.as_mut(), subagents.as_ref(),
                        ).await? {
                            verdict_tasks.shutdown().await;
                            return Ok(None);
                        }
                        if request.reply.is_closed() || acp_exited.is_cancelled() { break; }
                        let changed = gate.changed.notified();
                        tokio::pin!(changed);
                        changed.as_mut().enable();
                        let mutation_changed = mutation_gate.changed.notified();
                        tokio::pin!(mutation_changed);
                        mutation_changed.as_mut().enable();
                        let owned_mutation_gate = mutation_gate.clone();
                        let exited = acp_exited.clone();
                        let shutdown = relay.quiesce_shutdown.clone();
                        let (attempt, returned, returned_drain) = relay.write(move |relay| {
                            let attempt = if request.reply.is_closed() || exited.is_cancelled() {
                                None
                            } else {
                                if let Some(guard) = shutdown.try_begin_reply() {
                                    let attempt = try_accept_quiesce_bounded(relay, &drain, &owned_mutation_gate, request.request.clone());
                                    if let QuiesceAttempt::Answer(_, Some(stop)) = &attempt { shutdown.record_accepted(stop.clone()); }
                                    Some((attempt, Some(guard)))
                                } else {
                                    Some((QuiesceAttempt::Answer(Box::new(compaction_error(RelayErrorCode::InvalidState, "worker is shutting down")), None), None))
                                }
                            };
                            (attempt, request, drain)
                        }).await;
                        request = returned;
                        drain = returned_drain;
                        match attempt {
                            None => break,
                            Some((QuiesceAttempt::Answer(answer, accepted), guard)) => {
                                let _ = request.reply.send((*answer, guard));
                                if let Some(accepted) = accepted {
                                    verdict_tasks.shutdown().await;
                                    return Ok(Some(accepted));
                                }
                                break;
                            }
                            Some((QuiesceAttempt::DrainMore, guard)) => {
                                drop(guard);
                                tokio::select! {
                                    biased;
                                    () = acp_exited.cancelled() => break,
                                    _ = request.reply.closed() => break,
                                    refresh = async { antigravity_refresh.as_mut().expect("guarded refresh receiver").recv().await }, if antigravity_refresh.is_some() => {
                                        if let Some(reply) = refresh {
                                            // A ready cut already holds dispatch; a reservation
                                            // waiting on this coordinator cannot start another scan.
                                            let _ = reply.send(None);
                                        } else {
                                            antigravity_refresh = None;
                                        }
                                    }
                                    event = events.recv() => {
                                        if let Some(event) = event {
                                            let mut capturing = capture.as_ref().map(|observer| Capture {
                                                observer, wakes: &mut dispatch_wakes, wake_pending: &mut wake_pending,
                                            });
                                            if record_one_runtime_event(
                                                &relay, &mut in_flight, event, &mut events,
                                                &mut session_configuration, &mut user_shells, &mut task_monitors,
                                                capturing.as_mut(), startup.as_mut(), subagents.as_ref(),
                                            ).await? {
                                                verdict_tasks.shutdown().await;
                                                return Ok(None);
                                            }
                                        } else {
                                            tokio::select! {
                                                () = acp_exited.cancelled() => break,
                                                _ = request.reply.closed() => break,
                                                () = &mut changed => {},
                                                () = &mut mutation_changed => {},
                                            }
                                        }
                                    }
                                    () = &mut changed => {}
                                    () = &mut mutation_changed => {}
                                }
                            }
                        }
                    }
                }
                _ = tokio::time::sleep_until(startup_deadline.unwrap_or_else(tokio::time::Instant::now)), if startup_deadline.is_some() && !cut_held => {
                    {
                        // Already received readiness precedes an uncommitted
                        // expiry. Bound the prefix by the actual queue so fresh
                        // chatter cannot starve the startup decision.
                        let queued = events.len();
                        let mut capturing = capture.as_ref().map(|observer| Capture {
                            observer,
                            wakes: &mut dispatch_wakes,
                            wake_pending: &mut wake_pending,
                        });
                        if record_queued_runtime_events(
                            &relay, &mut in_flight, &mut events, &mut session_configuration,
                            &mut user_shells, &mut task_monitors, queued, capturing.as_mut(), startup.as_mut(),
                            subagents.as_ref(),
                        ).await? {
                            verdict_tasks.shutdown().await;
                            return Ok(None);
                        }
                    }
                    if startup.as_ref().and_then(|startup| startup.deadline)
                        .is_none_or(|deadline| tokio::time::Instant::now() < deadline) {
                        recover_authentication(&relay).await?;
                        dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                        continue;
                    }
                    let cause = format!("the harness made no session startup progress for {}s; use Restart agent to retry in the existing environment", mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT.as_secs());
                    let mut flight = in_flight.clone();
                    let failure_cause = cause.clone();
                    let (result, flight_out) = relay.write(move |state| {
                        let result = (|| -> Result<bool> {
                            if state.worker_writes_held() { return Ok(false); }
                            state.set_acp_ready(false);
                            if !state.close_pending() {
                                interrupt_in_flight_locked(state, &mut flight, &failure_cause)?;
                                state.record_observation(RelayObservation::ElicitationsCleared)?;
                            }
                            Ok(true)
                        })();
                        (result, flight)
                    }).await;
                    in_flight = flight_out;
                    if !result? { continue; }
                    // The worker ends here: the runtime owner stops ACP and the
                    // exit record carries the typed failure, so the daemon stops
                    // restarting this harness and reports why.
                    reload_failure_resolution(&relay, cause.clone()).await?;
                    verdict_tasks.shutdown().await;
                    return Err(anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure {
                        kind: None,
                        message: cause,
                    }));
                }
                wake = async {
                    if wake_pending {
                        Some(())
                    } else {
                        dispatch_wakes.recv().await
                    }
                }, if wake_pending || wakes_open => {
                    wake_pending = false;
                    if wake.is_none() {
                        wakes_open = false;
                    } else {
                        // A wake only says durable work may now be available.
                        // Runtime events already in the channel always belong
                        // before any newly admitted checkpoint cut. Sample the
                        // relay ordinal before taking the queued event count so
                        // a later BeginCheckpoint submitted after newer events
                        // arrive cannot reuse this wake's drained prefix.
                        let wake_watermark = relay.read(|relay| relay.latest_ordinal()).await;
                        let queued = events.len();
                        let mut capturing = capture.as_ref().map(|observer| Capture {
                            observer,
                            wakes: &mut dispatch_wakes,
                            wake_pending: &mut wake_pending,
                        });
                        if record_queued_runtime_events(
                            &relay,
                            &mut in_flight,
                            &mut events,
                            &mut session_configuration,
                            &mut user_shells,
                            &mut task_monitors,
                            queued,
                            capturing.as_mut(),
                            startup.as_mut(),
                            subagents.as_ref(),
                        ).await? {
                            verdict_tasks.shutdown().await;
                            return Ok(None);
                        }
                        checkpoint_watermark = checkpoint_watermark.max(wake_watermark);
                        recover_authentication(&relay).await?;
                        dispatch_pending_async(
                            &mut checkpoint_watermark,
                            &events,
                            &relay,
                            &commands,
                            &mut in_flight,
                            session_configuration.is_ready(),
                            &mut user_shells,
                        ).await?;
                    }
                }
                _ = tokio::time::sleep_until(text_wake_at), if text_deadline.is_some() => {
                    relay.write(|relay| relay.flush_pending_text_chunk()).await?;
                }
                event = events.recv() => {
                    let Some(event) = event else {
                        interrupt_in_flight(
                            &relay,
                            &mut in_flight,
                            "ACP runtime stopped before the command completed",
                        ).await?;
                        verdict_tasks.shutdown().await;
                        return Ok(None);
                    };
                    let mut capturing = capture.as_ref().map(|observer| Capture {
                        observer,
                        wakes: &mut dispatch_wakes,
                        wake_pending: &mut wake_pending,
                    });
                    if record_runtime_event_batch(
                        &relay,
                        &mut in_flight,
                        event,
                        &mut events,
                        &mut session_configuration,
                        &mut user_shells,
                        &mut task_monitors,
                        capturing.as_mut(),
                        startup.as_mut(),
                        subagents.as_ref(),
                    ).await? {
                        verdict_tasks.shutdown().await;
                        return Ok(None);
                    }
                    recover_authentication(&relay).await?;
                    dispatch_pending_async(
                        &mut checkpoint_watermark,
                        &events,
                        &relay,
                        &commands,
                        &mut in_flight,
                        session_configuration.is_ready(),
                        &mut user_shells,
                    ).await?;
                }
                _ = tokio::time::sleep_until(mailbox_lease_wake_at), if mailbox_lease_deadline.is_some() && !held => {
                    let deadline = mailbox_lease_deadline.expect("guarded mailbox lease timer");
                    let expired = relay.write(|relay| relay.expire_mailbox_hook_lease_and_promote(mj_core::clock::epoch_millis())).await?;
                    if expired {
                        dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                    } else {
                        // A wall-clock adjustment can make a monotonic timer fire before
                        // the persisted deadline. Retry with a bounded delay, not a spin.
                        mailbox_lease_timer = Some((
                            deadline,
                            tokio::time::Instant::now() + std::time::Duration::from_secs(1),
                        ));
                    }
                }
                _ = tokio::time::sleep_until(wake_at), if capacity_deadline.is_some() && !held => {
                    let deadline = capacity_deadline.expect("guarded retry timer");
                    let admitted = relay.write(move |relay| relay.submit_due_capacity_retry(deadline, mj_core::clock::epoch_millis())).await?;
                    if !admitted {
                        // Wait for readiness/control changes without spinning on an overdue timer.
                        capacity_timer = capacity_deadline.map(|deadline| (deadline,
                            tokio::time::Instant::now() + std::time::Duration::from_secs(1)));
                    }
                    dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                }
                _ = tokio::time::sleep_until(stop_at), if stop_timer.is_some() && !held => {
                    let (turn, _) = stop_timer.take().expect("guarded stop timer");
                    // Ending the turn is a managed child's turn ending like any
                    // other: observe its work first, then replay what arrived.
                    let mut deferred = std::collections::VecDeque::new();
                    let facts = match capture.as_ref() {
                        Some(observer) => {
                            relay.write(|relay| relay.flush_pending_text_chunk()).await?;
                            Some(capture_while_open(
                                &mut Capture {
                                    observer,
                                    wakes: &mut dispatch_wakes,
                                    wake_pending: &mut wake_pending,
                                },
                                &relay,
                                &mut events,
                                &mut deferred,
                            ).await)
                        },
                        None => None,
                    };
                    relay.write(move |state| {
                        state.offer_settle_facts(facts);
                        let ended = state.end_unanswered_harness_turn_stop(turn);
                        state.offer_settle_facts(None);
                        ended
                    }).await?;
                    let mut capturing = capture.as_ref().map(|observer| Capture {
                        observer,
                        wakes: &mut dispatch_wakes,
                        wake_pending: &mut wake_pending,
                    });
                    if record_events_in_order(
                        &relay, &mut in_flight, deferred, &mut events, &mut session_configuration,
                        &mut user_shells, &mut task_monitors, capturing.as_mut(), startup.as_mut(),
                        subagents.as_ref(),
                    ).await? {
                        verdict_tasks.shutdown().await;
                        return Ok(None);
                    }
                    // A checkpoint barrier may have been waiting for this turn.
                    dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                }
                _ = kimi_poll.tick(), if task_monitors.kimi.is_some() && !held => {
                    task_monitors.kimi
                        .as_mut()
                        .expect("Kimi poll branch is guarded")
                        .refresh(&relay, false)
                        .await?;
                    // A harness turn Kimi started or settled is visible only in
                    // its native journal; a driverless turn sends no ACP event
                    // that would otherwise run this after the refresh.
                    dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                }
                reply = async { antigravity_refresh.as_mut().expect("guarded refresh receiver").recv().await }, if antigravity_refresh.is_some() => {
                    if let Some(reply) = reply {
                        if held { let _ = reply.send(None); }
                        else if let Some(monitor) = task_monitors.antigravity.as_mut() {
                            monitor.request_idle_reservation_refresh(&relay, reply).await?;
                        } else {
                            let epoch = relay.read(|relay| relay.antigravity_hook_epoch()).await;
                            let _ = reply.send(Some(epoch));
                        }
                    } else { antigravity_refresh = None; }
                }
                outcome = async { task_monitors.antigravity.as_mut().expect("guarded scan").wait_in_flight_scan().await }, if task_monitors.antigravity.as_ref().is_some_and(AntigravityTaskMonitor::has_in_flight_scan) && !held => {
                    task_monitors.antigravity.as_mut().expect("guarded scan").complete_in_flight_scan(&relay, outcome).await?;
                }
                _ = antigravity_poll.tick(), if task_monitors.antigravity.is_some() && !held => {
                    task_monitors.antigravity.as_mut().expect("guarded poll").start_periodic_poll(&relay).await?;
                }
                _ = verdict_poll.tick(), if verdict.is_some() => {}
                result = login_reads.join_next(), if !login_reads.is_empty() => {
                    match result {
                        Some(Ok((revision, Ok(login)))) => {
                            relay.write(move |relay| relay.login_identity.observe(revision, login)).await;
                            recover_authentication(&relay).await?;
                            dispatch_pending_async(&mut checkpoint_watermark, &events, &relay, &commands, &mut in_flight, session_configuration.is_ready(), &mut user_shells).await?;
                        }
                        Some(Ok((_, Err(error)))) => tracing::warn!(%error, "could not initialize the Claude login identity"),
                        Some(Err(error)) => return Err(error).context("Claude login reader failed"),
                        None => unreachable!("guarded login read task"),
                    }
                }
                result = verdict_tasks.join_next(), if !verdict_tasks.is_empty() && !held => {
                    match result {
                        Some(Ok((generation, _assessment, mut attempt, answer))) => {
                            if verdict_generation == Some(generation) {
                                verdict_generation = None;
                            }
                            let locator_client = verdict.clone();
                            let locator = relay.write(move |relay| {
                                if !relay.replied_verdict_is_current(generation) {
                                    attempt.finish("discarded", "activity_or_generation_changed");
                                    return Ok::<_, anyhow::Error>(None);
                                }
                                match answer {
                                    Ok(answer) => {
                                        let reason = relay.apply_glide_assessment(generation, answer)?;
                                        attempt.finish("applied", reason);
                                        if reason == "user_input_required" && let Some(completed) = relay.question_locator_completion(generation) {
                                            match relay.question_locator_request(generation) {
                                                Some(request) if request.message_ids.len() == 1 => {
                                                    let id = mj_core::activity::question_locator::transcript_stable_id(&request.message_ids[0]);
                                                    if let (Some(id), Some(client)) = (&id, &locator_client) {
                                                        client.log_single_question(&relay.turn_context().session_id(), &request, id);
                                                    }
                                                    relay.finish_question_locator(completed, id)?;
                                                }
                                                Some(request) if locator_client.is_some() => return Ok(Some((completed, request, relay.turn_context().session_id()))),
                                                _ => { relay.finish_question_locator(completed, None)?; },
                                            }
                                        }
                                    }
                                    Err(error) => {
                                        let reason = if crate::acp::verdict_client::final_refusal(&error).is_some() {
                                            "classifier_rejected"
                                        } else {
                                            "request_failed"
                                        };
                                        relay.fail_turn_assessment(generation, reason)?;
                                        attempt.finish("unchanged", reason);
                                    }
                                }
                                Ok(None)
                            }).await?;
                            if let Some((completed, request, session)) = locator {
                                let client = verdict.clone().expect("verified classifier client");
                                let task = locator_tasks.spawn(async move {
                                    let result = client.locate_question(&session, &request).await;
                                    (request.message_ids, result)
                                }.with_current_subscriber());
                                locator_completions.insert(task.id(), completed);
                            }
                        }
                        Some(Err(error)) if !error.is_cancelled() => {
                            tracing::warn!(target: "mj_jev", %error, "completed-turn classifier task failed");
                            if let Some(generation) = verdict_generation.take() {
                                relay.write(move |relay| relay.fail_turn_assessment(generation, "classifier_task_failed")).await?;
                            }
                        }
                        _ => {}
                    }
                    recover_authentication(&relay).await?;
                }
                result = locator_tasks.join_next_with_id(), if !locator_tasks.is_empty() && !held => {
                    if let Some(result) = result {
                        let (task_id, target) = match result {
                            Ok((task_id, (ids, Ok(index)))) => (
                                task_id,
                                index.and_then(|index| ids.get(index))
                                    .and_then(|id| mj_core::activity::question_locator::transcript_stable_id(id)),
                            ),
                            Ok((task_id, (_, Err(error)))) => {
                                tracing::warn!(target: "mj_jev", %error, "question locator failed");
                                (task_id, None)
                            }
                            Err(error) => {
                                tracing::warn!(target: "mj_jev", %error, "question locator task failed");
                                (error.id(), None)
                            }
                        };
                        if let Some(completed) = locator_completions.remove(&task_id) {
                            relay.write(move |relay| relay.finish_question_locator(completed, target)).await?;
                        }
                    }
                }
            }
        }
    })
}

/// Consult the same identity that credential installation publishes. This is
/// supplemental evidence; neither dispatch nor recovery waits on filesystem I/O.
async fn recover_authentication(relay: &Arc<RelayCell>) -> Result<()> {
    relay
        .write(|state| {
            if let Some((ordinal, _)) = state.authentication_retry_intent()
                && let Some(login) = state.login_identity.snapshot().1
            {
                state.submit_authentication_retry(ordinal, &login)?;
            }
            Ok(())
        })
        .await
}

/// What observing a sub-agent's finishing prompt needs from its coordinator:
/// the observer, and the channel that says a command has been accepted.
pub(crate) struct Capture<'a> {
    pub(crate) observer: &'a crate::work_facts::WorkObserver,
    pub(crate) wakes: &'a mut mpsc::Receiver<()>,
    pub(crate) wake_pending: &'a mut bool,
}

/// Observe a sub-agent's work for the prompt that is finishing, together with
/// whatever else must happen before its outcome is published (`prepare`, which
/// for Kimi waits for the turn's native records to settle): the time added is
/// the slowest of them, not their sum. The next turn cannot start meanwhile: the
/// next prompt is dispatched by this task after the outcome is recorded.
///
/// There is no timeout of ours. The observation ends by itself, or is cancelled
/// by what really ends a turn early: the harness stopping or restarting, its
/// event channel closing, or the relay holding a cancellation or a Close it
/// has not yet delivered (this task is what dispatches those, so they would otherwise wait behind a
/// Git read that does not return; dropping the observation kills its Git
/// children). A park waits for the report, which waits for the outcome. The
/// outcome is then published with the facts unavailable and the reason. Events
/// that arrive while it runs belong after the outcome, and are kept, in order,
/// in `deferred`. Any wake consumed here sets `capture.wake_pending` so the
/// coordinator's wake arm still runs and advances `checkpoint_watermark`.
async fn capture_while_open(
    capture: &mut Capture<'_>,
    relay: &Arc<RelayCell>,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    deferred: &mut std::collections::VecDeque<RuntimeEvent>,
) -> mj_core::work_facts::WorkFacts {
    // The relay is asked on entry and on every wake, never only on a wake: the
    // wake of a command accepted just before this prompt's event was drained is
    // already consumed, and the command is still waiting for this task.
    const COMMAND_ACCEPTED: &str =
        "a cancellation or close was accepted while the turn's observation was being taken";
    if relay
        .read(|state| state.undelivered_cancellation_or_close_pending())
        .await
    {
        return mj_core::work_facts::WorkFacts::unavailable(COMMAND_ACCEPTED);
    }
    let observation = crate::work_facts::capture(capture.observer);
    tokio::pin!(observation);
    let mut wakes_open = true;
    loop {
        tokio::select! {
            biased;
            facts = &mut observation => return facts,
            wake = capture.wakes.recv(), if wakes_open => match wake {
                // The coordinator finds the closed channel itself afterwards.
                None => wakes_open = false,
                Some(()) => {
                    *capture.wake_pending = true;
                    if relay.read(|state| state.undelivered_cancellation_or_close_pending()).await {
                        return mj_core::work_facts::WorkFacts::unavailable(COMMAND_ACCEPTED);
                    }
                }
            },
            event = events.recv() => match event {
                None => {
                    return mj_core::work_facts::WorkFacts::unavailable(
                        "the harness exited while the turn's observation was being taken",
                    );
                }
                Some(event) => {
                    let ends = matches!(
                        event,
                        RuntimeEvent::Stopped | RuntimeEvent::HarnessRestarting { .. }
                    );
                    deferred.push_back(event);
                    if ends {
                        return mj_core::work_facts::WorkFacts::unavailable(
                            "the harness stopped while the turn's observation was being taken",
                        );
                    }
                }
            },
        }
    }
}

/// Record the queued ACP output ahead of the Stop's durable turn boundary.
#[allow(clippy::too_many_arguments)]
async fn settle_antigravity_turn(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    mut capture: Option<&mut Capture<'_>>,
    mut startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    let queued = events.len();
    if record_queued_runtime_events(
        relay,
        in_flight,
        events,
        session_configuration,
        user_shells,
        task_monitors,
        queued,
        capture.as_deref_mut(),
        startup.as_deref_mut(),
        subagents,
    )
    .await?
    {
        return Ok(true);
    }
    if !relay
        .read(|relay| relay.has_pending_antigravity_turn_settle())
        .await
    {
        return Ok(false);
    }

    if let Some(monitor) = task_monitors.antigravity.as_mut() {
        monitor.refresh(relay, true).await?;
    }
    let mut deferred = std::collections::VecDeque::new();
    let facts = match capture.as_deref_mut() {
        Some(capture) => {
            relay
                .write(|relay| relay.flush_pending_text_chunk())
                .await?;
            Some(capture_while_open(capture, relay, events, &mut deferred).await)
        }
        None => None,
    };
    let reportable = relay
        .write(move |relay| {
            relay.offer_settle_facts(facts);
            let settled = relay.settle_pending_antigravity_harness_turn();
            relay.offer_settle_facts(None);
            settled?;
            // This settlement does not pass through `record_runtime_event_with_facts`,
            // so take its reportability here under the same lock and deliver it.
            Ok::<_, anyhow::Error>(relay.take_reportable_local_finish())
        })
        .await?;
    deliver_local_finish(
        subagents,
        &RecordedRuntimeEvent {
            stopped: false,
            reportable,
        },
    );
    record_events_in_order(
        relay,
        in_flight,
        deferred,
        events,
        session_configuration,
        user_shells,
        task_monitors,
        capture,
        startup,
        subagents,
    )
    .await
}

/// Prepare, observe (for a sub-agent's finishing prompt) and record one runtime
/// event, then the events that arrived while it was observed.
#[allow(clippy::too_many_arguments)]
async fn record_one_runtime_event(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    capture: Option<&mut Capture<'_>>,
    startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    record_events_in_order(
        relay,
        in_flight,
        std::collections::VecDeque::from([event]),
        events,
        session_configuration,
        user_shells,
        task_monitors,
        capture,
        startup,
        subagents,
    )
    .await
}

/// Record `queue` in order. What arrives while one event is observed belongs
/// after it, and is itself a later event of the same kind: it is judged by the
/// same rule, so an autonomous turn that ends inside an observation is
/// observed too.
#[allow(clippy::too_many_arguments)]
async fn record_events_in_order(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    mut queue: std::collections::VecDeque<RuntimeEvent>,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    mut capture: Option<&mut Capture<'_>>,
    mut startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    while let Some(event) = queue.pop_front() {
        let mut deferred = std::collections::VecDeque::new();
        // Boxed: the observation's future is large, and tests run on small stacks.
        let result = Box::pin(observe_and_record(
            relay,
            in_flight,
            event,
            events,
            &mut deferred,
            session_configuration,
            user_shells,
            task_monitors,
            capture.as_deref_mut(),
            startup.as_deref_mut(),
            subagents,
        ))
        .await;
        events.applied();
        let stopped = result?;
        if stopped {
            return Ok(true);
        }
        queue.append(&mut deferred);
    }
    Ok(false)
}

#[allow(clippy::too_many_arguments)]
async fn observe_and_record(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    mut event: RuntimeEvent,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    deferred: &mut std::collections::VecDeque<RuntimeEvent>,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    capture: Option<&mut Capture<'_>>,
    mut startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    if tool_call_finished(&event)
        && let Some(monitor) = &task_monitors.ref_monitor
    {
        monitor.tool_finished();
    }
    // One rule for "a managed child's turn ended": a prompt of ours finishing,
    // or the harness ending a turn it started on its own.
    let finishing_prompt = if matches!(event, RuntimeEvent::PromptFinished { .. }) {
        true
    } else {
        let (returned_event, settles) = relay
            .read(move |relay| {
                let settles = relay.event_settles_autonomous_turn(&event);
                (event, settles)
            })
            .await;
        event = returned_event;
        settles
    };
    let work_facts = match capture.filter(|_| finishing_prompt) {
        Some(capture) => {
            // The coordinator cannot service its text timer while capturing facts.
            relay
                .write(|relay| relay.flush_pending_text_chunk())
                .await?;
            let (prepared, facts) = tokio::join!(
                task_monitors.prepare_event(relay, &mut event),
                capture_while_open(capture, relay, events, deferred),
            );
            prepared?;
            Some(facts)
        }
        None => {
            task_monitors.prepare_event(relay, &mut event).await?;
            None
        }
    };
    let reload = match &mut event {
        RuntimeEvent::HarnessRestarting { reload, .. } => {
            reload.take().and_then(HarnessReload::take)
        }
        _ => None,
    };
    track_user_shell_completion(user_shells, &event);
    let recorded = record_runtime_event_with_startup_async(
        relay,
        in_flight,
        event,
        session_configuration,
        work_facts,
        startup.as_deref_mut(),
    )
    .await;
    if let Some((transition, applied)) = reload {
        let result = match recorded {
            Ok(recorded) => apply_harness_reload_transition(relay, task_monitors, transition)
                .await
                .map(|runtime| (recorded, runtime)),
            Err(error) => Err(error),
        };
        return match result {
            Ok((recorded, runtime)) => {
                if runtime.is_some() {
                    *session_configuration = SessionConfiguration::OpeningReload;
                    // Overlay and configurators belong to preparation; only the
                    // replacement bridge's startup consumes this deadline.
                    if let Some(startup) = startup {
                        *startup = HarnessStartup::new();
                    }
                }
                let _ = applied.send(Ok(runtime));
                deliver_local_finish(subagents, &recorded);
                Ok(recorded.stopped)
            }
            Err(error) => {
                let resolution = reload_failure_resolution(relay, format!("{error:#}")).await?;
                let committed = matches!(
                    resolution,
                    crate::acp::ReloadResolution::FailedAfterCommit(_)
                );
                let _ = applied.send(Err(resolution));
                if committed {
                    Err(startup_failure(format!("{error:#}")))
                } else {
                    Err(error)
                }
            }
        };
    }
    let recorded = recorded?;
    deliver_local_finish(subagents, &recorded);
    Ok(recorded.stopped)
}

/// Hand off a completed turn's local report without blocking the coordinator.
fn deliver_local_finish(
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
    recorded: &RecordedRuntimeEvent,
) {
    if recorded.stopped {
        return;
    }
    if let (Some(endpoint), Some(reportable)) = (subagents, &recorded.reportable) {
        endpoint.spawn_local_finish(reportable.clone());
    }
}

fn startup_failure(message: String) -> anyhow::Error {
    anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure {
        kind: None,
        message,
    })
}

fn reload_failure_resolution_locked(
    state: &mut DurableRelay,
    message: String,
) -> Result<crate::acp::ReloadResolution> {
    if let Some(existing) = state.failed_after_commit_reload_message() {
        return Ok(crate::acp::ReloadResolution::FailedAfterCommit(existing));
    }
    let pending_exists = state
        .root()
        .join(mj_core::worker_launch::PENDING_RELOAD_FILE)
        .exists();
    let committed = state.committed_reload_operation();
    if pending_exists || committed.is_some() {
        let identity = committed.or_else(|| {
            let operational = state.operational_state();
            Some((
                operational.in_place_move_hold?.operation_id,
                operational.store_id?,
            ))
        });
        if let Some((operation, store)) = identity
            && let Err(error) =
                state.mark_in_place_harness_failed_after_commit(&operation, &store, message.clone())
        {
            tracing::warn!(%error, "could not persist post-commit reload failure");
        }
        Ok(crate::acp::ReloadResolution::FailedAfterCommit(message))
    } else {
        Ok(crate::acp::ReloadResolution::RefusedBeforeCommit(message))
    }
}
pub(super) async fn reload_failure_resolution(
    relay: &Arc<RelayCell>,
    message: String,
) -> Result<crate::acp::ReloadResolution> {
    relay
        .write(move |state| reload_failure_resolution_locked(state, message))
        .await
}
#[cfg(all(test, unix))]
fn reload_failure_resolution_blocking(
    relay: &Arc<RelayCell>,
    message: String,
) -> Result<crate::acp::ReloadResolution> {
    relay.write_blocking(move |state| reload_failure_resolution_locked(state, message))
}

pub(super) async fn apply_harness_reload_transition(
    relay: &Arc<RelayCell>,
    task_monitors: &mut TaskMonitors,
    mut transition: HarnessReloadTransition,
) -> Result<Option<AppliedReloadRuntime>> {
    let mut next_ref_root = None;
    let runtime = if let Some(action) = transition.commit.take() {
        let CommittedReloadAction {
            root,
            shared_subagents,
            capabilities,
            mut pending,
            git_setup,
            mut launch_config,
            disk_launch,
            mut environment,
            mut supervisor_spec,
        } = action;
        let staged = !pending.candidate_id.is_empty();
        if staged {
            let path = git_setup.keep();
            pending.git_setup_name = Some(
                path.file_name()
                    .context("private Git setup name")?
                    .to_string_lossy()
                    .into_owned(),
            );
            let commit_root = root.clone();
            let commit_pending = pending.clone();
            mj_core::runtime::spawn_blocking(move || {
                super::super::reload_commit::commit_pending_reload(&commit_root, &commit_pending)
            })
            .await??;
            let operation_id = pending.operation_id.clone();
            let expected_store_id = pending.expected_store_id.clone();
            relay
                .write(move |relay| {
                    relay.mark_in_place_harness_committed(&operation_id, &expected_store_id)
                })
                .await?;
            apply_reload_with_project_memory(
                task_monitors.project_memory.clone(),
                root.clone(),
                pending,
                launch_config.project_memory.clone(),
            )
            .await?;
        } else {
            publish_git_setup(&root, git_setup)?;
        }
        let before = launch_config.environment.clone();
        let (registered, boundary, mailbox) = apply_profile_configuration(
            &root,
            &mut launch_config,
            capabilities,
            &environment,
            None,
            &CancellationToken::new(),
        )
        .await?;
        apply_profile_environment_delta(
            &launch_config,
            &before,
            &mut environment,
            &mut supervisor_spec,
        );
        if !staged {
            if launch_config.no_github_credentials {
                mj_core::credentials::remove_github_token(&root.join("github-token"))?;
            }
            disk_launch.write(&root.join("launch.json"))?;
        }
        // The listener follows the committed launch; a refused reload leaves
        // the previous harness's socket unchanged.
        let subagents = if capabilities.subagent_role.is_some() || launch_config.github_subscribe {
            Some(shared_subagents.ensure_endpoint(
                &tokio::runtime::Handle::current(),
                &root,
                relay.clone(),
                launch_config.subagent_kind,
                launch_config.handback_tool,
                capabilities.subagent_role.is_some(),
                None,
            )?)
        } else {
            shared_subagents.close_socket(&root)?;
            None
        };
        // Both paths have committed the launch. A crash before this line is
        // settled when the next worker start adopts the same launch.
        let adopted_launch = launch_config.clone();
        relay
            .write(move |relay| relay.adopt_launch(&adopted_launch))
            .await?;
        let supervisor_path = root.join("acp-supervisor.json");
        mj_core::runtime::spawn_blocking(move || {
            let bytes = serde_json::to_vec(&supervisor_spec)?;
            super::super::reload_commit::atomic_private_write(&supervisor_path, &bytes)
        })
        .await??;
        next_ref_root = Some(launch_config.cwd.clone());
        transition.boundary_mailbox_hook_available = boundary;
        transition.mailbox_delivery_mode = mailbox;
        let socket = crate::acp::launch_subagent_mcp_socket(
            &root,
            &launch_config,
            capabilities.subagent_role,
            registered,
        );
        let util_mcp_active = task_monitors
            .util_mcp
            .as_ref()
            .map(|controller| {
                controller.reconcile(
                    launch_config.harness,
                    environment.clone(),
                    launch_config.github_subscribe,
                    subagents.clone(),
                )
            })
            .transpose()?
            .unwrap_or(false);
        Some(AppliedReloadRuntime {
            committed: staged,
            environment,
            subagent_mcp_socket: socket,
            util_mcp_socket: if util_mcp_active {
                crate::acp::launch_util_mcp_socket(
                    &root,
                    launch_config.harness,
                    launch_config.github_subscribe,
                    registered,
                )
            } else {
                None
            },
            managed_subagent: capabilities.managed_subagent,
        })
    } else {
        None
    };
    let HarnessReloadTransition {
        commit: _,
        harness,
        claude_login_path,
        boundary_mailbox_hook_available,
        mailbox_delivery_mode,
        credentials,
        shared_credentials,
    } = transition;
    // Stop holds the endpoint read guard until it applies its SQLite sample.
    // Drain those hooks before retiring state they may have just written.
    shared_credentials.set(credentials.clone()).await;
    relay
        .write(move |state| {
            state.set_turn_verdict_harness(harness);
            state.authentication_login_path = claude_login_path;
            state.set_steering_delivery_mode(harness, boundary_mailbox_hook_available);
            state.update_mailbox_delivery_mode(mailbox_delivery_mode);
            state.set_harness_turn_policy(harness_turn_policy_for(harness));
            state.set_background_work_policy(background_work_policy_for(harness));
            state.retire_harness_process_state()
        })
        .await?;
    let login_identity = relay.read(|state| state.login_identity.clone()).await;
    if let Ok(endpoint) = &credentials {
        if let Err(error) = requests::observe_initial_login(endpoint, &login_identity).await {
            tracing::warn!(%error, "could not read committed login before harness restart");
        }
    } else {
        login_identity.observe_file(None);
    }
    let util_mcp = task_monitors.util_mcp.take();
    let ref_monitor = task_monitors.ref_monitor.take();
    let project_memory = task_monitors.project_memory.clone();
    *task_monitors = TaskMonitors::new(harness, &credentials);
    task_monitors.util_mcp = util_mcp;
    task_monitors.project_memory = project_memory;
    task_monitors.ref_monitor = ref_monitor;
    if let Some(root) = next_ref_root {
        task_monitors.watch_git_refs(root, relay);
    }
    Ok(runtime)
}

async fn apply_reload_with_project_memory(
    memory: ProjectMemoryEndpoint,
    root: PathBuf,
    pending: mj_core::worker_launch::PendingInPlaceReload,
    next_memory: Option<super::super::ProjectMemoryLaunchConfig>,
) -> Result<()> {
    #[cfg(test)]
    memory.reload_io_requested.notify_one();
    let permit = memory
        .io
        .clone()
        .acquire_owned()
        .await
        .expect("project memory I/O semaphore is never closed");
    mj_core::runtime::spawn_blocking(move || {
        let _permit = permit;
        super::super::reload_commit::sync_pending_reload_dir(&root)?;
        super::super::reload_commit::apply_committed_reload(&root, &pending)?;
        *memory.config.write().expect("project memory config lock") = next_memory;
        Ok::<_, anyhow::Error>(())
    })
    .await??;
    Ok(())
}

fn record_runtime_event_with_startup_locked(
    relay: &mut DurableRelay,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
    session_configuration: &mut SessionConfiguration,
    work_facts: Option<mj_core::work_facts::WorkFacts>,
    startup: Option<&mut HarnessStartup>,
) -> Result<RecordedRuntimeEvent> {
    let restarting = matches!(
        event,
        RuntimeEvent::HarnessRestarting { .. } | RuntimeEvent::ContextClearing { .. }
    );
    let milestone = match &event {
        RuntimeEvent::Connected {
            protocol_version: Some(_),
            capabilities: Some(_),
            ..
        } => Some(StartupPhase::Initialized),
        RuntimeEvent::SessionStarted { .. } | RuntimeEvent::ContextCleared { .. } => {
            Some(StartupPhase::Opened)
        }
        _ => None,
    };
    let configured = matches!(event, RuntimeEvent::SessionConfigured { .. });
    let prompt_finished = matches!(event, RuntimeEvent::PromptFinished { .. });
    if *session_configuration == SessionConfiguration::OpeningReload
        || (!session_configuration.is_ready() && relay.committed_reload_operation().is_some())
    {
        let failure = match &event {
            RuntimeEvent::SessionFault { message } => Some(message.clone()),
            RuntimeEvent::Stopped => {
                Some("ACP runtime stopped before replacement harness opened".to_owned())
            }
            _ => None,
        };
        if let Some(message) = failure {
            reload_failure_resolution_locked(relay, message.clone())?;
            return Err(startup_failure(message));
        }
    }
    let failure = match &event {
        RuntimeEvent::SessionFault { message }
            if startup.is_some()
                && matches!(
                    *session_configuration,
                    SessionConfiguration::Opening | SessionConfiguration::OpeningReload
                ) =>
        {
            let (cause, diagnostics) = message.split_once('\n').unwrap_or((message, ""));
            let failure = anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure {
                kind: None,
                message: cause.to_owned(),
            });
            Some(if diagnostics.is_empty() {
                failure
            } else {
                failure.context(diagnostics.to_owned())
            })
        }
        _ => None,
    };
    let recorded = record_runtime_event_locked(relay, in_flight, event, work_facts)?;
    if let Some(failure) = failure {
        // The worker exits before the runtime's Stopped is recorded. Clear
        // any question the bridge asked while opening, as Stopped would, so
        // no invisible question outlives this harness. In-flight commands
        // are left for the next boot's recovery.
        relay.record_observation(RelayObservation::ElicitationsCleared)?;
        return Err(failure);
    }
    if configured {
        relay.finish_committed_reload()?;
        *session_configuration = SessionConfiguration::Ready;
    } else if (restarting || (prompt_finished && !relay.is_acp_ready()))
        && session_configuration.is_ready()
    {
        // Allow dispatch again only after the fresh bridge configures itself.
        // Its failure is no longer a failure to open this worker's session.
        *session_configuration = SessionConfiguration::Reopening;
    }
    if let Some(startup) = startup {
        startup.observe_event(
            restarting,
            milestone,
            session_configuration.is_ready() && relay.operational_state().native_session_is_ready(),
        );
    }
    Ok(recorded)
}

async fn record_runtime_event_with_startup_async(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
    configuration: &mut SessionConfiguration,
    facts: Option<mj_core::work_facts::WorkFacts>,
    startup: Option<&mut HarnessStartup>,
) -> Result<RecordedRuntimeEvent> {
    let mut flight = std::mem::take(in_flight);
    let mut config = *configuration;
    let mut start = startup.as_deref().cloned();
    let (result, flight_out, config_out, start_out) = relay
        .write(move |relay| {
            let result = record_runtime_event_with_startup_locked(
                relay,
                &mut flight,
                event,
                &mut config,
                facts,
                start.as_mut(),
            );
            (result, flight, config, start)
        })
        .await;
    *in_flight = flight_out;
    *configuration = config_out;
    if let (Some(target), Some(value)) = (startup, start_out) {
        *target = value;
    }
    result
}
#[cfg(all(test, unix))]
fn record_runtime_event_with_startup(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
    configuration: &mut SessionConfiguration,
    facts: Option<mj_core::work_facts::WorkFacts>,
    startup: Option<&mut HarnessStartup>,
) -> Result<RecordedRuntimeEvent> {
    let mut flight = std::mem::take(in_flight);
    let mut config = *configuration;
    let mut start = startup.as_deref().cloned();
    let (result, flight_out, config_out, start_out) = relay.write_blocking(move |relay| {
        let result = record_runtime_event_with_startup_locked(
            relay,
            &mut flight,
            event,
            &mut config,
            facts,
            start.as_mut(),
        );
        (result, flight, config, start)
    });
    *in_flight = flight_out;
    *configuration = config_out;
    if let (Some(target), Some(value)) = (startup, start_out) {
        *target = value;
    }
    result
}

/// Record the complete batch already emitted by the ACP runtime before
/// admitting a checkpoint barrier. A command event may itself materialize
/// several durable observations, and queued notification events belong to
/// the cut ahead of any waiting barrier.
#[allow(clippy::too_many_arguments)]
async fn record_runtime_event_batch(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    first: RuntimeEvent,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    mut capture: Option<&mut Capture<'_>>,
    mut startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    if record_one_runtime_event(
        relay,
        in_flight,
        first,
        events,
        session_configuration,
        user_shells,
        task_monitors,
        capture.as_deref_mut(),
        startup.as_deref_mut(),
        subagents,
    )
    .await?
    {
        return Ok(true);
    }
    let queued = events.len();
    record_queued_runtime_events(
        relay,
        in_flight,
        events,
        session_configuration,
        user_shells,
        task_monitors,
        queued,
        capture,
        startup,
        subagents,
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn record_queued_runtime_events(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    events: &mut crate::runtime_event_channel::RuntimeEventReceiver,
    session_configuration: &mut SessionConfiguration,
    user_shells: &mut crate::user_shell::UserShellRegistry,
    task_monitors: &mut TaskMonitors,
    maximum: usize,
    mut capture: Option<&mut Capture<'_>>,
    mut startup: Option<&mut HarnessStartup>,
    subagents: Option<&crate::worker_runtime::subagents::SubagentEndpoint>,
) -> Result<bool> {
    for recorded in 0..maximum {
        match events.try_recv() {
            Ok(event) => {
                if record_one_runtime_event(
                    relay,
                    in_flight,
                    event,
                    events,
                    session_configuration,
                    user_shells,
                    task_monitors,
                    capture.as_deref_mut(),
                    startup.as_deref_mut(),
                    subagents,
                )
                .await?
                {
                    return Ok(true);
                }
                if (recorded + 1) % 256 == 0 {
                    tokio::task::yield_now().await;
                }
            }
            Err(mpsc::error::TryRecvError::Empty) => return Ok(false),
            Err(mpsc::error::TryRecvError::Disconnected) => {
                interrupt_in_flight(
                    relay,
                    in_flight,
                    "ACP runtime stopped before the command completed",
                )
                .await?;
                return Ok(true);
            }
        }
    }
    Ok(false)
}

pub(crate) fn track_user_shell_completion(
    user_shells: &mut crate::user_shell::UserShellRegistry,
    event: &RuntimeEvent,
) {
    if let RuntimeEvent::UserShellFinished { request_id, .. } = event {
        user_shells.completed(request_id);
    }
}

#[cfg(all(test, unix))]
pub(crate) fn record_runtime_event(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
) -> Result<bool> {
    let mut flight = in_flight.clone();
    let (result, flight_out) = relay.write_blocking(move |relay| {
        let result = record_runtime_event_locked(relay, &mut flight, event, None);
        (result, flight)
    });
    *in_flight = flight_out;
    result.map(|recorded| recorded.stopped)
}

/// Record one runtime event. `work_facts` is what the worker observed of its
/// agent's work for a finishing prompt, published with that prompt's outcome.
fn record_runtime_event_locked(
    relay: &mut DurableRelay,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    event: RuntimeEvent,
    work_facts: Option<mj_core::work_facts::WorkFacts>,
) -> Result<RecordedRuntimeEvent> {
    let stopped = matches!(event, RuntimeEvent::Stopped);
    // A prompt's facts ride in its own outcome below; for any other event they
    // are what a settlement of an autonomous turn takes. Every event replaces
    // them, so none outlives the event it was observed for.
    let work_facts = if matches!(event, RuntimeEvent::PromptFinished { .. }) {
        relay.offer_settle_facts(None);
        work_facts
    } else {
        relay.offer_settle_facts(work_facts);
        None
    };
    // Whether this event can wait behind a ready checkpoint barrier is the
    // relay's decision, made where it journals (`append_relay_event`). An
    // event that journals nothing leaves the cut held.
    match event {
        RuntimeEvent::Connected {
            protocol_version: Some(protocol_version),
            capabilities: Some(capabilities),
            agent_info,
            steering_supported,
            ..
        } => {
            crate::worker_runtime::record_startup_step(relay.root(), "acp-initialized");
            relay.record_observation(RelayObservation::AgentInitialized {
                protocol_version,
                capabilities,
                agent_info,
                runtime: None,
            })?;
            relay.set_steering_supported(steering_supported);
            // Every bridge that advertises the steering extension queues the
            // steer until the running turn can take it, at its next tool
            // boundary. Hook-based harnesses (Claude, Antigravity) also steer
            // automatically when their boundary hook is installed.
            let automatic_steering = relay.effective_steering_supported() == Some(true);
            relay.set_automatic_steering(automatic_steering);
        }
        RuntimeEvent::Connected { .. } => {
            relay.record_observation(RelayObservation::Warning {
                message: "ACP initialized without capability metadata".into(),
            })?;
        }
        RuntimeEvent::BridgeRetired {
            terminal_connection_id,
        } => {
            relay.retire_agent_terminal_connection(&terminal_connection_id)?;
        }
        RuntimeEvent::ContextClearing { .. } => {
            // The previous bridge has exited, including when opening the new
            // conversation fails and /clear rolls back to its native session.
            relay.retire_harness_process_state()?;
        }
        RuntimeEvent::ContextCleared {
            request_id,
            native_session_id,
            memory,
        } => {
            relay.record_command_completed(
                &request_id,
                RelayCommandOutcome::ContextCleared {
                    native_session_id,
                    memory,
                },
            )?;
            in_flight.remove(&request_id);
        }
        RuntimeEvent::SessionStarted {
            native_session_id,
            resumed,
            native_continuity_lost,
            replaced_unused_native_session_id,
            ..
        } => {
            crate::worker_runtime::record_startup_step(relay.root(), "acp-session-open");
            relay.begin_pending_parked_move()?;
            relay.record_observation(RelayObservation::SessionOpened {
                native_session_id,
                resumed,
                native_continuity_lost,
                replaced_unused_native_session_id,
            })?;
            relay.complete_pending_parked_move()?;
        }
        RuntimeEvent::SessionConfigured { config_options } => {
            relay.record_observation(RelayObservation::SessionConfigured { config_options })?;
        }
        RuntimeEvent::NativeSessionUsed => {
            relay.mark_native_session_used()?;
        }
        RuntimeEvent::SessionModesConfigured { modes } => {
            relay.record_observation(RelayObservation::SessionModesConfigured { modes })?;
        }
        RuntimeEvent::NativeAgent { event } => {
            relay.record_observation(RelayObservation::NativeAgent { event })?;
        }
        RuntimeEvent::NativeGoalResumeSent {
            resume_id,
            goal,
            applied,
        } => {
            relay.native_goal_resume_sent(resume_id, goal)?;
            applied.acknowledge();
        }
        RuntimeEvent::NativeGoalResumeRejected { resume_id } => {
            relay.native_goal_resume_rejected(resume_id);
        }
        RuntimeEvent::SessionUpdate { update } => {
            let typed = serde_json::from_value::<SessionUpdate>(update).map_err(|error| {
                anyhow::anyhow!("decode ACP session update for relay journal: {error}")
            });
            match typed {
                Ok(update) => {
                    relay.record_session_update(update)?;
                }
                Err(error) => {
                    relay.record_observation(RelayObservation::Warning {
                        message: format!("{error:#}"),
                    })?;
                    return Err(error);
                }
            }
        }
        // Historical runtime payloads can still appear in old transcripts.
        RuntimeEvent::ClaudeBackgroundTasksChanged { .. }
        | RuntimeEvent::ClaudeAsyncTaskControlChanged { .. } => {}
        RuntimeEvent::AirTaskChanged { session_id, update } => {
            relay.air_task_changed(session_id, update)?;
        }
        RuntimeEvent::ClaudeTurnResult(result) => {
            relay.claude_turn_result(&result)?;
        }
        RuntimeEvent::ElicitationRequested { request } => {
            relay.record_observation(RelayObservation::ElicitationRequested { request })?;
        }
        RuntimeEvent::GuardianReviewed { review } => {
            relay.record_observation(RelayObservation::GuardianReviewed { review })?;
        }
        RuntimeEvent::ElicitationResolved {
            elicitation_id,
            action,
            reply,
            answers,
            permission_decision,
        } => {
            relay.record_observation(RelayObservation::ElicitationResolved {
                elicitation_id,
                action,
                reply,
                answers,
                permission_decision,
            })?;
        }
        RuntimeEvent::PromptFinished {
            request_id,
            stop_reason,
            usage,
            diagnostic,
        } => {
            if relay.operator_away.take_restart_after_prompt(&request_id) {
                relay.clear_acp_readiness();
                if diagnostic.as_ref().and_then(|d| d.code.as_deref()) == Some("local_session_busy")
                {
                    relay.record_mcode_stale_turn(request_id.clone());
                }
            }
            in_flight.remove(&request_id);
            relay.record_command_completed(
                &request_id,
                RelayCommandOutcome::Prompt {
                    stop_reason,
                    usage,
                    diagnostic,
                    work_facts: work_facts.map(Box::new),
                },
            )?;
        }
        RuntimeEvent::ConfigApplied {
            request_id,
            key,
            value,
            config_options,
        } => {
            if request_id.is_empty() {
                // Hel applied this selector for itself, recovering a session
                // whose saved value the harness dropped, so no relay command
                // is waiting to be completed. Publish the catalogue the value
                // came from first: the accepted pair is normalized against
                // whatever options are current when the value lands.
                relay.record_observation(RelayObservation::SessionConfigured { config_options })?;
                relay.record_observation(RelayObservation::ConfigurationUpdated { key, value })?;
            } else {
                relay.record_observation(RelayObservation::ConfigurationUpdated { key, value })?;
                relay.record_observation(RelayObservation::SessionConfigured { config_options })?;
                relay.record_command_completed(&request_id, RelayCommandOutcome::Configured)?;
                in_flight.remove(&request_id);
            }
        }
        RuntimeEvent::GoalControlApplied { request_id } => {
            relay.record_command_completed(&request_id, RelayCommandOutcome::GoalControlled)?;
            in_flight.remove(&request_id);
        }
        RuntimeEvent::SessionModeApplied {
            request_id,
            mode_id: _,
            config_options,
            modes,
        } => {
            relay.record_observation(RelayObservation::SessionConfigured { config_options })?;
            relay.record_observation(RelayObservation::SessionModesConfigured { modes })?;
            relay.record_command_completed(&request_id, RelayCommandOutcome::SessionModeSet)?;
            in_flight.remove(&request_id);
        }
        RuntimeEvent::CommandRejected {
            request_id,
            message,
            reason,
        } => {
            in_flight.remove(&request_id);
            relay.record_command_rejected(&request_id, reason, message)?;
        }
        RuntimeEvent::CommandInterrupted {
            request_id,
            message,
            reason,
        } => {
            in_flight.remove(&request_id);
            relay.record_command_interrupted(&request_id, reason, message)?;
        }
        RuntimeEvent::CancelApplied { request_id } => {
            in_flight.remove(&request_id);
            relay.record_command_completed(&request_id, RelayCommandOutcome::Cancelled)?;
        }
        RuntimeEvent::SteeringUnconfirmed {
            request_id,
            message,
        } => {
            relay.record_observation(RelayObservation::SteeringUnconfirmed {
                command_id: request_id,
                message,
            })?;
        }
        RuntimeEvent::SteerApplied {
            request_id,
            queued_command_id,
        } => {
            in_flight.remove(&request_id);
            relay.record_command_completed(
                &request_id,
                RelayCommandOutcome::Steered { queued_command_id },
            )?;
        }
        RuntimeEvent::SteerReturned {
            request_id,
            queued_command_id,
        } => {
            in_flight.remove(&request_id);
            relay.record_command_completed(
                &request_id,
                RelayCommandOutcome::SteeringReturned { queued_command_id },
            )?;
        }
        RuntimeEvent::CloseApplied { request_id } => {
            relay.record_observation(RelayObservation::NativeAgent {
                event: mj_core::native_agent::NativeAgentEvent::Disconnected,
            })?;
            in_flight.remove(&request_id);
            relay.record_command_completed(&request_id, RelayCommandOutcome::Closed)?;
            relay.record_observation(RelayObservation::Closed)?;
        }
        RuntimeEvent::Notice { message } => {
            relay.record_observation(RelayObservation::Notice { message })?;
        }
        RuntimeEvent::SessionFault { message } => {
            relay.record_observation(RelayObservation::SessionFault {
                reason: mj_core::event_outcome::OutcomeReason::RuntimeUnavailable,
                message,
            })?;
        }
        RuntimeEvent::Warning { message } => {
            relay.record_observation(RelayObservation::Warning { message })?;
        }
        RuntimeEvent::HarnessRestarting { message, .. } => {
            // Close admission before interrupting anything: interruption may
            // otherwise promote a replacement ahead of SessionRestarted.
            relay.clear_acp_readiness();
            relay.record_observation(RelayObservation::NativeAgent {
                event: mj_core::native_agent::NativeAgentEvent::Disconnected,
            })?;
            relay.retire_harness_process_state()?;
            relay.record_observation(RelayObservation::Warning {
                message: message.clone(),
            })?;
            let mut interrupted: Vec<_> = std::mem::take(in_flight).into_iter().collect();
            // Record the prompt before its controls: terminating a cancel
            // clears its target, which recovery needs to honor the user's stop.
            interrupted.sort_by_key(|(_, command)| {
                command.kind() != mj_core::relay::RelayCommandKind::Prompt
            });
            for (command_id, _) in interrupted {
                relay.record_command_interrupted(
                    &command_id,
                    mj_core::event_outcome::OutcomeReason::WorkerRestarted,
                    message.clone(),
                )?;
            }
            relay.record_observation(RelayObservation::SessionRestarted)?;
        }
        RuntimeEvent::TerminalClosed {
            terminal_id,
            mut output,
            mut truncated,
            exit_code,
            signal,
        } => {
            // Cap here rather than letting `clamp_observation` fire: that
            // keeps the head of a string, and a terminal's tail is what
            // says how the command ended.
            truncated |= mj_core::relay::truncate_start_with_marker(
                &mut output,
                mj_core::relay::TERMINAL_JOURNAL_OUTPUT_BYTES,
            );
            relay.record_observation(RelayObservation::TerminalOutput {
                terminal_id: terminal_id.clone(),
                output,
                truncated,
                exit_code,
                signal,
            })?;
            relay.agent_terminal_closed(&terminal_id)?;
        }
        RuntimeEvent::TerminalStartFailed { terminal_id } => {
            relay.agent_terminal_start_failed(&terminal_id)?;
        }
        RuntimeEvent::TerminalStarted {
            terminal_id,
            command,
            started_at_ms,
        } => {
            relay.admit_agent_terminal(mj_core::relay::ActiveAgentTerminal {
                terminal_id,
                command,
                started_at_ms,
            })?;
        }
        RuntimeEvent::UserShellOutput {
            request_id,
            command,
            stdout,
            stderr,
            stdout_truncated,
            stderr_truncated,
        } => {
            relay.record_observation(RelayObservation::UserShellOutput {
                command_id: request_id,
                command,
                stdout,
                stderr,
                stdout_truncated,
                stderr_truncated,
            })?;
        }
        RuntimeEvent::UserShellFinished { request_id, result } => {
            relay
                .record_command_completed(&request_id, RelayCommandOutcome::UserShell { result })?;
        }
        RuntimeEvent::Stopped => {
            relay.record_observation(RelayObservation::NativeAgent {
                event: mj_core::native_agent::NativeAgentEvent::Disconnected,
            })?;
            relay.clear_acp_readiness();
            relay.retire_harness_process_state()?;
            relay.record_observation(RelayObservation::ElicitationsCleared)?;
            if relay.operational_state().execution != mj_core::relay::RelayExecutionState::Closed {
                relay.record_observation(RelayObservation::Warning {
                    message: "ACP runtime stopped".into(),
                })?;
            }
            for (command_id, _) in std::mem::take(in_flight) {
                relay.record_command_interrupted(
                    &command_id,
                    mj_core::event_outcome::OutcomeReason::RuntimeStopped,
                    "ACP runtime stopped before the command completed",
                )?;
            }
        }
    }
    // An event that settled nothing leaves the observation unused.
    relay.offer_settle_facts(None);
    Ok(RecordedRuntimeEvent {
        stopped,
        reportable: relay.take_reportable_local_finish(),
    })
}

async fn interrupt_in_flight(
    relay: &Arc<RelayCell>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    message: &str,
) -> Result<()> {
    let mut flight = in_flight.clone();
    let message = message.to_owned();
    let (result, flight_out) = relay
        .write(move |state| {
            let result = interrupt_in_flight_locked(state, &mut flight, &message);
            (result, flight)
        })
        .await;
    *in_flight = flight_out;
    result
}

fn interrupt_in_flight_locked(
    relay: &mut DurableRelay,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    message: &str,
) -> Result<()> {
    relay.record_observation(RelayObservation::SessionFault {
        reason: mj_core::event_outcome::OutcomeReason::RuntimeUnavailable,
        message: message.into(),
    })?;
    for (command_id, _) in std::mem::take(in_flight) {
        relay.record_command_interrupted(
            &command_id,
            mj_core::event_outcome::OutcomeReason::RuntimeFailure,
            message,
        )?;
    }
    Ok(())
}

/// Hand durable work to the ACP runtime through capacity reserved before
/// the claim, so dispatch never waits. The command channel is shared with
/// out-of-band senders (compaction, elicitation answers); they now compete
/// for the same permits instead of stealing capacity a claim already
/// counted on. That matters because a coordinator parked on a send stops
/// draining ACP's bounded event channel, which stops the runtime that
/// would have drained these commands: a cycle nothing breaks.
///
/// A reserved permit carries no durable state, so reserve -> durable claim -> permit send
/// keeps the claim-before-dispatch contract: a crash between the claim and
/// the send leaves the command in flight for restart interruption, exactly
/// as before.
pub(crate) async fn dispatch_pending_async(
    checkpoint_watermark: &mut u64,
    events: &mpsc::Receiver<RuntimeEvent>,
    relay: &Arc<RelayCell>,
    commands: &mpsc::Sender<CommandRequest>,
    in_flight: &mut BTreeMap<String, RelayCommand>,
    session_configured: bool,
    user_shells: &mut crate::user_shell::UserShellRegistry,
) -> Result<()> {
    let mut permits = Vec::new();
    while let Ok(permit) = commands.try_reserve() {
        permits.push(permit);
    }
    let observed_ordinal = dispatch_user_shells_async(relay, user_shells).await?;
    // `observed_ordinal` was read on the relay writer before checking whether
    // `events` is empty: if `events` is empty now, every checkpoint accepted at
    // or below `observed_ordinal` had no queued runtime events ahead of it,
    // advancing the monotonic watermark. Any checkpoint submitted after the
    // watermark waits until either `events` empties or its own wake drains its
    // preceding prefix, while earlier checkpoints retain eligibility across
    // later dispatch attempts even under a continuous event flood.
    if events.is_empty() {
        *checkpoint_watermark = (*checkpoint_watermark).max(observed_ordinal);
    }
    let max_checkpoint_ordinal = (*checkpoint_watermark > 0).then_some(*checkpoint_watermark);
    let count = permits.len();
    let (pending, root) = relay
        .write(move |state| {
            let mut claimed = state.claim_pending_commands_with_checkpoint_limit(
                session_configured,
                count,
                max_checkpoint_ordinal,
            )?;
            claimed.sort_by_key(|item| item.accepted_ordinal);
            let mut pending = Vec::new();
            for item in claimed {
                if matches!(&item.command, RelayCommand::BeginCheckpoint { .. }) {
                    state.record_checkpoint_ready(&item.command_id)?;
                } else if let Some(command) = acp_command(&item) {
                    pending.push((item, command));
                } else {
                    state.record_command_rejected(
                        &item.command_id,
                        mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                        "relay-local command was unexpectedly claimed for ACP dispatch",
                    )?;
                }
            }
            Ok::<_, anyhow::Error>((pending, state.root().to_path_buf()))
        })
        .await?;
    permits.truncate(pending.len());
    let mut permits = permits.into_iter();
    for (claimed, command) in pending {
        let command = match command {
            CommandRequest::Prompt { request_id, prompt }
                if mj_core::attachment::has_references(&prompt) =>
            {
                CommandRequest::PromptAttachments {
                    request_id,
                    prompt,
                    root: root.clone(),
                }
            }
            CommandRequest::Steer {
                request_id,
                active_prompt_id,
                mut steering_prompt,
            } => {
                steering_prompt.attachment_root = Some(root.clone());
                CommandRequest::Steer {
                    request_id,
                    active_prompt_id,
                    steering_prompt,
                }
            }
            CommandRequest::Cancel {
                request_id,
                mut steering_prompt,
            } => {
                if let Some(steering) = &mut steering_prompt {
                    steering.attachment_root = Some(root.clone());
                }
                CommandRequest::Cancel {
                    request_id,
                    steering_prompt,
                }
            }
            command => command,
        };
        permits
            .next()
            .expect("every claimed command holds a reserved ACP command permit")
            .send(command);
        in_flight.insert(claimed.command_id, claimed.command);
    }
    Ok(())
}
async fn dispatch_user_shells_async(
    relay: &Arc<RelayCell>,
    user_shells: &mut crate::user_shell::UserShellRegistry,
) -> Result<u64> {
    let slots = user_shells.available_slots();
    let (claimed, mut observed_ordinal) = relay
        .write(move |state| {
            let claimed = state.claim_pending_user_shell_commands_up_to(slots)?;
            Ok::<_, anyhow::Error>((claimed, state.latest_ordinal()))
        })
        .await?;
    for claimed in claimed {
        match claimed.command {
            RelayCommand::RunUserShell { command } => {
                if let Err(error) = user_shells.start(claimed.command_id.clone(), command.clone()) {
                    let error = format!("{error:#}");
                    observed_ordinal = relay
                        .write(move |state| {
                            state.record_command_completed(
                                &claimed.command_id,
                                RelayCommandOutcome::UserShell {
                                    result: mj_core::relay::UserShellResult {
                                        command,
                                        stdout: String::new(),
                                        stderr: String::new(),
                                        stdout_truncated: false,
                                        stderr_truncated: false,
                                        exit_code: None,
                                        signal: None,
                                        duration_ms: 0,
                                        status: mj_core::relay::UserShellStatus::Failed,
                                        error: Some(error),
                                    },
                                },
                            )?;
                            Ok::<_, anyhow::Error>(state.latest_ordinal())
                        })
                        .await?;
                }
            }
            RelayCommand::CancelUserShell { shell_command_id } => {
                let cancellation = user_shells.cancel(&shell_command_id);
                observed_ordinal = relay
                    .write(move |state| {
                        if cancellation == crate::user_shell::UserShellCancelOutcome::NotRunning
                            && state
                                .operational_state()
                                .active_user_shells
                                .iter()
                                .any(|shell| shell.command_id == shell_command_id)
                        {
                            state.record_command_interrupted(
                                &shell_command_id,
                                mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                                "shell command was cancelled before it started",
                            )?;
                        }
                        state.record_command_completed(
                            &claimed.command_id,
                            RelayCommandOutcome::UserShellCancelled,
                        )?;
                        Ok::<_, anyhow::Error>(state.latest_ordinal())
                    })
                    .await?;
            }
            _ => unreachable!("only user shell commands are claimed here"),
        }
    }
    Ok(observed_ordinal)
}

pub(crate) fn acp_command(claimed: &ClaimedRelayCommand) -> Option<CommandRequest> {
    let request_id = claimed.command_id.clone();
    match &claimed.command {
        RelayCommand::ClearContext => Some(CommandRequest::ClearContext { request_id }),
        command @ (RelayCommand::Prompt { .. }
        | RelayCommand::HandbackReminder { .. }
        | RelayCommand::HoldFollowUp { .. }
        | RelayCommand::MailboxWake { .. }
        | RelayCommand::ContinueAuthorizedWork { .. }
        | RelayCommand::ResumeAfterQuota { .. }) => {
            let mut prompt = command
                .prompt_blocks_for_command(&claimed.command_id)
                .expect("prompt command")
                .into_owned();
            if let Some(context) = &claimed.hidden_prompt_context {
                prompt.insert(0, crate::acp::hidden_context_block(context.clone()));
            }
            if !claimed.quota_interrupted_input.is_empty() {
                let mut retained = vec![agent_client_protocol::v1::schema::ContentBlock::from(
                    mj_core::continuation::QUOTA_REPLAY_NOTE,
                )];
                retained.extend(claimed.quota_interrupted_input.iter().cloned());
                retained.extend(prompt);
                prompt = retained;
            }
            Some(CommandRequest::Prompt { request_id, prompt })
        }
        RelayCommand::SetConfig { key, value } => Some(CommandRequest::SetConfig {
            request_id,
            key: key.clone(),
            value: value.clone(),
        }),
        RelayCommand::GoalControl { action } => Some(CommandRequest::GoalControl {
            request_id,
            action: *action,
        }),
        RelayCommand::SetSessionMode { mode_id } => Some(CommandRequest::SetSessionMode {
            request_id,
            mode_id: mode_id.clone(),
        }),
        RelayCommand::RestoreExecutionMode => {
            Some(CommandRequest::RestoreExecutionMode { request_id })
        }
        RelayCommand::Steer {
            active_prompt_id, ..
        } => claimed
            .steering_prompt
            .clone()
            .map(|steering_prompt| CommandRequest::Steer {
                request_id,
                active_prompt_id: active_prompt_id.clone(),
                steering_prompt,
            }),
        RelayCommand::CancelTurnFor { active_prompt_id }
        | RelayCommand::ApplyQueuedFor {
            active_prompt_id, ..
        } => Some(CommandRequest::CancelTurnFor {
            request_id,
            active_prompt_id: active_prompt_id.clone(),
        }),
        RelayCommand::CancelTurnTarget { target } => {
            use mj_core::relay::TurnInterruptTarget::*;
            match target {
                ActivePrompt { command_id }
                | QueuedRestart { command_id }
                | CapacityRetry { command_id } => Some(CommandRequest::CancelTurnFor {
                    request_id,
                    active_prompt_id: command_id.clone(),
                }),
                Autonomous { .. } | GoalResume { .. } => {
                    Some(CommandRequest::CancelUnpromptedTurn {
                        request_id,
                        target: target.clone(),
                    })
                }
                QuotaRecovery { .. } => None,
            }
        }
        RelayCommand::CancelTurn => Some(CommandRequest::Cancel {
            request_id,
            steering_prompt: None,
        }),
        RelayCommand::Cancel => Some(CommandRequest::Cancel {
            request_id,
            steering_prompt: claimed.steering_prompt.clone(),
        }),

        RelayCommand::Close { .. } => Some(CommandRequest::Close { request_id }),
        RelayCommand::BeginCheckpoint { .. }
        | RelayCommand::RunUserShell { .. }
        | RelayCommand::CancelUserShell { .. }
        | RelayCommand::RemoveQueuedPrompt { .. }
        | RelayCommand::ClearQueuedPrompts
        | RelayCommand::CompleteCheckpoint { .. }
        | RelayCommand::ReleaseCheckpoint { .. }
        | RelayCommand::AdvanceRecoveryFloor { .. }
        | RelayCommand::InstallPromptContext { .. }
        | RelayCommand::RecordNotice { .. }
        | RelayCommand::SetSubagentWait { .. }
        | RelayCommand::SeedAssessmentContext { .. }
        | RelayCommand::DismissQuestion { .. }
        | RelayCommand::ClearNotifications { .. }
        | RelayCommand::NotificationsRead { .. }
        | RelayCommand::SetQuotaRecovery { .. }
        | RelayCommand::ResolveSteering { .. }
        | RelayCommand::DeliverMailboxEvent { .. }
        | RelayCommand::SetReviewOpen { .. }
        | RelayCommand::RecordLocalHandback { .. }
        | RelayCommand::RecordLocalFinish { .. } => None,
    }
}

/// Which native thread this worker should try to resume. Always the identity
/// the journal recorded last, if there is one: the launch configuration can
/// still name a thread this session already replaced. ACP decides how to open
/// that identity using `DurableRelay::native_session_history` as evidence.
pub(crate) fn accepted_config_for_boot(
    config: &WorkerLaunchConfig,
    relay: &DurableRelay,
    resume_session: Option<&str>,
) -> acp::AcceptedSessionConfig {
    if config
        .parked_move
        .as_ref()
        .and_then(|parked| parked.discard_native_session_id.as_deref())
        .is_some()
        && resume_session.is_none()
    {
        return Default::default();
    }
    let state = relay.operational_state();
    acp::AcceptedSessionConfig::from_configuration(&state.config, &state.config_options)
}

pub(crate) fn select_resume_session(
    config: &WorkerLaunchConfig,
    relay: &DurableRelay,
) -> Option<String> {
    let native_session_id = relay.operational_state().native_session_id;
    if native_session_id.is_some()
        && native_session_id.as_deref()
            == config
                .parked_move
                .as_ref()
                .and_then(|parked| parked.discard_native_session_id.as_deref())
    {
        return None;
    }
    native_session_id.or_else(|| config.native_session_id.clone())
}

/// A native identity that arrived with the launch configuration was created
/// somewhere other than this journal, which therefore cannot show what the
/// thread contains. Record that durably before the thread is used again, so a
/// later resume failure can never be answered by replacing it. The one
/// exception is a relay restored from a checkpoint with no visible prompt
/// on the thread (I2-7). That hint allows the typed missing-session fallback
/// after a reload attempt.
pub(crate) fn record_imported_native_identity(
    config: &WorkerLaunchConfig,
    relay: &mut DurableRelay,
) -> Result<()> {
    if config.native_session_id.is_some()
        && relay.operational_state().native_session_id.is_none()
        && !relay.restored_native_session_unused()
    {
        relay.mark_native_session_used()?;
    }
    Ok(())
}

pub(crate) enum CheckpointChange {
    Begin(String),
    /// The barrier no longer belongs to this connection, whether it ended
    /// through a full completion or an early dispatch release.
    Ended(String),
}

pub(crate) fn checkpoint_change(request: &RelayRequest) -> Option<CheckpointChange> {
    if let RelayRequest::ReserveIdle { command_id }
    | RelayRequest::ReserveSuspendIdle { command_id } = request
    {
        return Some(CheckpointChange::Begin(command_id.clone()));
    }
    let RelayRequest::Submit {
        command_id,
        command,
    } = request
    else {
        return None;
    };
    match command {
        RelayCommand::BeginCheckpoint { .. } => Some(CheckpointChange::Begin(command_id.clone())),
        RelayCommand::CompleteCheckpoint { barrier_command_id }
        | RelayCommand::ReleaseCheckpoint { barrier_command_id } => {
            Some(CheckpointChange::Ended(barrier_command_id.clone()))
        }
        _ => None,
    }
}

pub(crate) fn report_fatal(
    fatal: &mpsc::Sender<anyhow::Error>,
    error: anyhow::Error,
    session_id: &str,
    reason: &str,
) {
    let detail = format!("{error:#}");
    tracing::error!(
        %session_id,
        %reason,
        error = %detail,
        "relay daemon reported a fatal failure"
    );
    if let Err(send_error) = fatal.try_send(error) {
        tracing::error!(
            %session_id,
            %reason,
            error = %send_error,
            "could not deliver relay fatal failure to daemon"
        );
    }
}

pub(crate) async fn release_checkpoint_barriers(
    relay: &Arc<RelayCell>,
    dispatch_wake: &mpsc::Sender<()>,
    checkpoint_barriers: BTreeSet<String>,
) -> Result<()> {
    if checkpoint_barriers.is_empty() {
        return Ok(());
    }
    let released = relay
        .write(move |relay| {
            let mut released = false;
            for command_id in checkpoint_barriers {
                released |= relay
                    .cancel_checkpoint_barrier_on_disconnect(&command_id)
                    .with_context(|| {
                        format!("release disconnected checkpoint barrier {command_id}")
                    })?
                    .is_some();
            }
            Ok::<_, anyhow::Error>(released)
        })
        .await?;
    if released {
        wake_dispatch_async(relay, dispatch_wake)
            .await
            .context("wake relay after releasing checkpoint barrier")?;
    }
    Ok(())
}
pub(super) async fn wake_dispatch_async(
    relay: &Arc<RelayCell>,
    dispatch_wake: &mpsc::Sender<()>,
) -> Result<()> {
    let checkpoint = relay
        .write(|state| {
            if state.is_quiesced() {
                Some(Ok(()))
            } else if state.operational_state().checkpoint_only {
                Some(state.dispatch_checkpoint_only())
            } else {
                None
            }
        })
        .await;
    if let Some(result) = checkpoint {
        return result;
    }
    match dispatch_wake.try_send(()) {
        Ok(()) | Err(mpsc::error::TrySendError::Full(())) => Ok(()),
        Err(mpsc::error::TrySendError::Closed(())) => {
            if relay
                .read(|state| {
                    state.operational_state().execution
                        == mj_core::relay::RelayExecutionState::Closed
                })
                .await
            {
                Ok(())
            } else {
                bail!("relay coordinator stopped")
            }
        }
    }
}
#[cfg(all(test, unix))]
pub(crate) fn wake_dispatch(
    relay: &Arc<RelayCell>,
    dispatch_wake: &mpsc::Sender<()>,
) -> Result<()> {
    let checkpoint = relay.write_blocking(|state| {
        if state.operational_state().checkpoint_only {
            Some(state.dispatch_checkpoint_only())
        } else {
            None
        }
    });
    if let Some(result) = checkpoint {
        return result;
    }
    match dispatch_wake.try_send(()) {
        Ok(()) | Err(mpsc::error::TrySendError::Full(())) => Ok(()),
        Err(mpsc::error::TrySendError::Closed(())) => {
            if relay.read_blocking(|state| {
                state.operational_state().execution == mj_core::relay::RelayExecutionState::Closed
            }) {
                Ok(())
            } else {
                bail!("relay coordinator stopped")
            }
        }
    }
}

#[cfg(all(test, unix))]
mod verdict_tests;

#[cfg(all(test, unix))]
mod mcode_restart_tests {
    use super::*;
    use crate::relay::test_support::{prompt, submit_relay};

    // Hard-won: #1751: a retry could enter the bridge before its failed turn was retired.
    #[test]
    fn prompt_completion_closes_admission_before_queued_prompt_can_dispatch() {
        let dir = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(dir.path(), "mcode-restart", "test").unwrap();
        relay.set_acp_ready(true);
        relay.set_turn_verdict_harness(mj_core::config::HarnessKind::Mcode);
        let first = prompt("work");
        submit_relay(&mut relay, "first-0001", first.clone());
        relay.claim_pending_commands(true).unwrap();
        submit_relay(&mut relay, "second-0002", prompt("next"));
        relay
            .operator_away
            .restart_after_prompt("first-0001".into());
        let mut in_flight = BTreeMap::from([("first-0001".to_owned(), first)]);
        let mut configuration = SessionConfiguration::Ready;
        record_runtime_event_with_startup_locked(
            &mut relay,
            &mut in_flight,
            RuntimeEvent::PromptFinished {
                request_id: "first-0001".into(),
                stop_reason: "error".into(),
                usage: None,
                diagnostic: Some(mj_core::diagnostic::TurnDiagnostic::from_acp(
                    &agent_client_protocol::Error::internal_error().data(serde_json::json!({
                        "code":"local_session_busy", "retryable":true, "reason":"turn-wait-timeout"
                    })),
                )),
            },
            &mut configuration,
            None,
            None,
        )
        .unwrap();
        assert!(!relay.is_acp_ready());
        assert!(!configuration.is_ready());
        assert!(
            relay
                .claim_pending_commands(configuration.is_ready())
                .unwrap()
                .is_empty()
        );
        record_runtime_event_with_startup_locked(
            &mut relay,
            &mut in_flight,
            RuntimeEvent::SessionConfigured {
                config_options: vec![],
            },
            &mut configuration,
            None,
            None,
        )
        .unwrap();
        assert!(relay.is_acp_ready());
        assert_eq!(
            relay.claim_pending_commands(true).unwrap()[0].command_id,
            "second-0002"
        );
    }
}

#[cfg(all(test, unix))]
mod startup_tests {
    use super::*;

    #[tokio::test]
    async fn quiescence_acp_exit_drains_events_despite_live_shell_sender() {
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "quiesce-test", "1.0.0").unwrap(),
        ));
        let (events, received) = crate::runtime_event_channel::channel(4);
        submit(
            &relay,
            "prompt-command",
            RelayCommand::Prompt {
                prompt: vec!["hello".into()],
            },
        );
        events
            .send(RuntimeEvent::SessionStarted {
                native_session_id: "native".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .await
            .unwrap();
        events
            .send(RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            })
            .await
            .unwrap();
        let shells = crate::user_shell::UserShellRegistry::new(
            temp.path().to_owned(),
            BTreeMap::new(),
            events.clone(),
        );
        let (_wake, wakes) = mpsc::channel(1);
        let (commands, mut requests) = mpsc::channel(1);
        let acp_exited = CancellationToken::new();
        let mut coordinator = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
            relay.clone(),
            received,
            wakes,
            commands,
            shells,
            TaskMonitors::default(),
            None,
            None,
            None,
            None,
            None,
            None,
            acp_exited.clone(),
        ));
        let dispatched = tokio::time::timeout(std::time::Duration::from_secs(5), requests.recv())
            .await
            .unwrap();
        assert!(
            matches!(dispatched, Some(CommandRequest::Prompt { request_id, .. }) if request_id == "prompt-command")
        );
        events
            .send(RuntimeEvent::Warning {
                message: "last ACP event".into(),
            })
            .await
            .unwrap();
        let acp_task = mj_core::runtime::spawn(async {
            Err::<(), _>(anyhow::anyhow!("ACP exited before Stopped"))
        });
        assert!(acp_task.await.unwrap().is_err());
        let result = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            await_coordinator_after_acp(&mut coordinator, &acp_exited),
        )
        .await
        .unwrap()
        .unwrap();
        assert!(result.is_none());
        let recorded = relay.read(|relay| relay.events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST).unwrap().iter().any(|event| matches!(&event.observation, RelayObservation::Warning { message } if message == "last ACP event"))).await;
        assert!(recorded);
        let interrupted = relay.read(|relay| relay.events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST).unwrap().iter().any(|event| matches!(&event.observation, RelayObservation::CommandInterrupted { command_id, reason: Some(mj_core::event_outcome::OutcomeReason::RuntimeFailure), message, .. } if command_id == "prompt-command" && message == "ACP runtime stopped before the command completed"))).await;
        assert!(
            interrupted,
            "the dispatched prompt must be interrupted on ACP exit"
        );
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn quiescence_returns_the_request_when_acp_exits_first() {
        const CHILD: &str = "MJ_TEST_QUIESCE_ACP_EXIT_CHILD";
        if std::env::var_os(CHILD).is_none() {
            for mode in ["success", "partial"] {
                let mut command = std::process::Command::new(std::env::current_exe().unwrap());
                command.args(["--exact", "worker_runtime::unix::dispatch::startup_tests::quiescence_returns_the_request_when_acp_exits_first", "--nocapture"]).env(CHILD, mode);
                let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
                assert!(
                    output.status.success(),
                    "{mode}: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
            }
            return;
        }
        mj_core::subprocess::orphans::become_subreaper().unwrap();
        let temp = tempfile::tempdir().unwrap();
        let partial = std::env::var(CHILD).unwrap() == "partial";
        if partial {
            std::fs::write(
                temp.path().join("test-fail-after-suspend-publication"),
                b"fail",
            )
            .unwrap();
        }
        let _owner = crate::worker_runtime::WorkerRootOwner::acquire(temp.path()).unwrap();
        crate::worker_runtime::record_startup_step(temp.path(), "test");
        let mut signal = crate::worker_stop::suspension::SuspendSignal::install(temp.path())
            .unwrap()
            .unwrap();
        mj_core::worker_suspend::write(
            temp.path(),
            mj_core::worker_suspend::ACCEPTED,
            &mj_core::worker_suspend::SuspendCapture {
                operation: "operation".into(),
                checkout: temp.path().into(),
                child_sessions: vec![],
            },
        )
        .unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "quiesce-test", "1.0.0").unwrap(),
        ));
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (events, received) = crate::runtime_event_channel::channel(4);
        let (_wake, wakes) = mpsc::channel(1);
        let (commands, _requests) = mpsc::channel(1);
        let shells = crate::user_shell::UserShellRegistry::new(
            temp.path().to_owned(),
            BTreeMap::new(),
            events,
        );
        let (quiesce, pending) = mpsc::unbounded_channel();
        let acp_exited = CancellationToken::new();
        let (reply, mut response) = oneshot::channel();
        let guard = relay.mutation_gate.try_enter().unwrap();
        let blocking_guard = guard.clone();
        let (started, started_rx) = oneshot::channel();
        let (release, release_rx) = std::sync::mpsc::channel();
        let caller = mj_core::runtime::spawn(async move {
            let _guard = guard;
            let worker = mj_core::runtime::spawn_blocking(move || {
                let _guard = blocking_guard;
                let _ = started.send(());
                release_rx.recv().unwrap();
            });
            let _ = worker.await;
        });
        started_rx.await.unwrap();
        caller.abort();
        let _ = caller.await;
        quiesce
            .send(QuiesceRequest {
                request: RelayRequest::RequestQuiesce {
                    operation: "operation".into(),
                    checkout: temp.path().into(),
                    child_sessions: vec![],
                    barrier_command_id: "barrier-1".into(),
                    expected: cut,
                },
                reply,
            })
            .unwrap();
        let mut event_task = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
            relay.clone(),
            received,
            wakes,
            commands,
            shells,
            TaskMonitors::default(),
            None,
            None,
            None,
            None,
            None,
            Some(pending),
            acp_exited.clone(),
        ));
        assert!(
            tokio::time::timeout(std::time::Duration::from_millis(100), &mut response)
                .await
                .is_err()
        );
        release.send(()).unwrap();
        let (response, _reply_guard) =
            tokio::time::timeout(std::time::Duration::from_secs(5), response)
                .await
                .unwrap()
                .unwrap();
        let acp_task = mj_core::runtime::spawn(async { Ok::<(), anyhow::Error>(()) });
        acp_task.await.unwrap().unwrap();
        let accepted = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            await_coordinator_after_acp(&mut event_task, &acp_exited),
        )
        .await
        .unwrap()
        .unwrap()
        .unwrap();
        assert_eq!(accepted.operation, "operation");
        assert!(relay.mutation_gate.try_enter().is_none());
        if partial {
            assert!(matches!(response, RelayResponseBody::Error { .. }));
        } else {
            assert!(matches!(
                response,
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::QuiesceAccepted
                }
            ));
        }
        assert_eq!(
            tokio::time::timeout(std::time::Duration::from_secs(5), signal.wait())
                .await
                .unwrap()
                .unwrap()
                .operation,
            accepted.operation
        );
    }

    #[tokio::test]
    async fn quiescence_drains_an_event_admitted_after_the_initial_drain() {
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "quiesce-test", "1.0.0").unwrap(),
        ));
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (sender, mut events) = crate::runtime_event_channel::channel(4);
        assert!(events.is_empty());
        sender
            .send(RuntimeEvent::SessionStarted {
                native_session_id: "native".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .await
            .unwrap();
        let request = RelayRequest::RequestQuiesce {
            operation: "operation".into(),
            checkout: temp.path().into(),
            child_sessions: vec![],
            barrier_command_id: "barrier-1".into(),
            expected: cut,
        };
        let gate = events.gate.clone().unwrap();
        let first = request.clone();
        let decision = relay
            .write(move |relay| try_accept_quiesce(relay, &gate, &Default::default(), first))
            .await;
        assert!(matches!(decision, QuiesceAttempt::DrainMore));
        let event = events.try_recv().unwrap();
        let (shell_events, _shell_received) = mpsc::channel(1);
        let mut shells = crate::user_shell::UserShellRegistry::new(
            temp.path().to_owned(),
            BTreeMap::new(),
            shell_events,
        );
        assert!(
            !record_one_runtime_event(
                &relay,
                &mut BTreeMap::new(),
                event,
                &mut events,
                &mut SessionConfiguration::Ready,
                &mut shells,
                &mut TaskMonitors::default(),
                None,
                None,
                None,
            )
            .await
            .unwrap()
        );
        let gate = events.gate.clone().unwrap();
        let decision = relay
            .write(move |relay| try_accept_quiesce(relay, &gate, &Default::default(), request))
            .await;
        let QuiesceAttempt::Answer(answer, None) = decision else {
            panic!("spoiled cut must be refused");
        };
        assert!(matches!(
            *answer,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::InvalidState,
                    ..
                }
            }
        ));
        assert!(!temp.path().join(mj_core::worker_suspend::REQUEST).exists());
    }

    #[tokio::test]
    async fn quiescence_drains_queued_runtime_events_before_checking_cut() {
        let temp = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "quiesce-test", "1.0.0").unwrap(),
        ));
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (events, received) = crate::runtime_event_channel::channel(16);
        events
            .send(RuntimeEvent::SessionStarted {
                native_session_id: "native".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .await
            .unwrap();
        let (_wake, wakes) = mpsc::channel(1);
        let (commands, _requests) = mpsc::channel(1);
        let (shell_events, _shell_received) = mpsc::channel(1);
        let shells = crate::user_shell::UserShellRegistry::new(
            temp.path().to_owned(),
            BTreeMap::new(),
            shell_events,
        );
        let (quiesce, pending) = mpsc::unbounded_channel();
        let (reply, response) = oneshot::channel();
        quiesce
            .send(QuiesceRequest {
                request: RelayRequest::RequestQuiesce {
                    operation: "operation".into(),
                    checkout: temp.path().into(),
                    child_sessions: vec![],
                    barrier_command_id: "barrier-1".into(),
                    expected: cut,
                },
                reply,
            })
            .unwrap();
        let coordinator = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
            relay,
            received,
            wakes,
            commands,
            shells,
            TaskMonitors::default(),
            None,
            None,
            None,
            None,
            None,
            Some(pending),
            CancellationToken::new(),
        ));
        let (answer, _reply_guard) =
            tokio::time::timeout(std::time::Duration::from_secs(5), response)
                .await
                .unwrap()
                .unwrap();
        assert!(matches!(
            answer,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::InvalidState,
                    ..
                }
            }
        ));
        assert!(!temp.path().join(mj_core::worker_suspend::REQUEST).exists());
        coordinator.abort();
        let _ = coordinator.await;
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn quiescence_completes_under_continuous_passive_output_and_resumes_senders_on_refusal() {
        const CHILD: &str = "MJ_TEST_QUIESCE_PASSIVE_FLOOD";
        if std::env::var_os(CHILD).is_none() {
            for mode in ["accepted", "refused", "mutation"] {
                let mut command = std::process::Command::new(std::env::current_exe().unwrap());
                command
                    .args([
                        "--exact",
                        "worker_runtime::unix::dispatch::startup_tests::quiescence_completes_under_continuous_passive_output_and_resumes_senders_on_refusal",
                        "--nocapture",
                    ])
                    .env(CHILD, mode);
                let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
                assert!(
                    output.status.success(),
                    "{mode}: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
            }
            return;
        }
        let mode = std::env::var(CHILD).unwrap();
        mj_core::subprocess::orphans::become_subreaper().unwrap();
        let temp = tempfile::tempdir().unwrap();
        let _owner = crate::worker_runtime::WorkerRootOwner::acquire(temp.path()).unwrap();
        crate::worker_runtime::record_startup_step(temp.path(), "test");
        let _signal = crate::worker_stop::suspension::SuspendSignal::install(temp.path())
            .unwrap()
            .unwrap();
        mj_core::worker_suspend::write(
            temp.path(),
            mj_core::worker_suspend::ACCEPTED,
            &mj_core::worker_suspend::SuspendCapture {
                operation: "operation".into(),
                checkout: temp.path().into(),
                child_sessions: vec![],
            },
        )
        .unwrap();
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(temp.path(), "quiesce-test", "1.0.0").unwrap(),
        ));
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (events, received) = crate::runtime_event_channel::channel(4);
        let (_wake, wakes) = mpsc::channel(1);
        let (commands, _requests) = mpsc::channel(1);
        let (shell_events, _shell_received) = mpsc::channel(1);
        let shells = crate::user_shell::UserShellRegistry::new(
            temp.path().to_owned(),
            BTreeMap::new(),
            shell_events,
        );
        let (quiesce, pending) = mpsc::unbounded_channel();
        let acp_exited = CancellationToken::new();
        let make_request = |reply| QuiesceRequest {
            request: RelayRequest::RequestQuiesce {
                operation: "operation".into(),
                checkout: temp.path().into(),
                child_sessions: vec![],
                barrier_command_id: "barrier-1".into(),
                expected: cut.clone(),
            },
            reply,
        };
        if mode == "accepted" {
            // Flood both try_send (like user_shell live output) and async send
            // with passive updates that leave the checkpoint cut valid.
            let try_sender = events.clone();
            let try_flood = mj_core::runtime::spawn(async move {
                while let Ok(()) | Err(mpsc::error::TrySendError::Full(_)) =
                    try_sender.try_send(RuntimeEvent::Notice {
                        message: "passive-try".into(),
                    })
                {
                    tokio::task::yield_now().await;
                }
            });
            let async_sender = events.clone();
            let async_flood = mj_core::runtime::spawn(async move {
                while async_sender
                    .send(RuntimeEvent::Warning {
                        message: "passive".into(),
                    })
                    .await
                    .is_ok()
                {
                    tokio::task::yield_now().await;
                }
            });
            let mut coordinator = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
                relay,
                received,
                wakes,
                commands,
                shells,
                TaskMonitors::default(),
                None,
                None,
                None,
                None,
                None,
                Some(pending),
                acp_exited.clone(),
            ));
            let (reply, response) = oneshot::channel();
            quiesce.send(make_request(reply)).unwrap();
            let (answer, _guard) =
                tokio::time::timeout(std::time::Duration::from_secs(5), response)
                    .await
                    .expect("bounded drain must accept under continuous passive output")
                    .unwrap();
            assert!(matches!(
                answer,
                RelayResponseBody::Ok {
                    payload: RelayResponsePayload::QuiesceAccepted
                }
            ));
            let accepted = tokio::time::timeout(
                std::time::Duration::from_secs(5),
                await_coordinator_after_acp(&mut coordinator, &acp_exited),
            )
            .await
            .unwrap()
            .unwrap()
            .unwrap();
            assert_eq!(accepted.operation, "operation");
            tokio::time::timeout(std::time::Duration::from_secs(5), try_flood)
                .await
                .unwrap()
                .unwrap();
            tokio::time::timeout(std::time::Duration::from_secs(5), async_flood)
                .await
                .unwrap()
                .unwrap();
            return;
        }
        if mode == "refused" {
            // Queue a passive event followed by a cut-spoiling event, hold an
            // unsent permit so the drain loop pauses admission, and prove a
            // newly waiting async sender resumes cleanly once the cut is refused.
            events
                .send(RuntimeEvent::Warning {
                    message: "passive".into(),
                })
                .await
                .unwrap();
            let held_permit = events.reserve().await.unwrap();
            let gate = received.gate.as_ref().unwrap().clone();
            let coordinator = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
                relay,
                received,
                wakes,
                commands,
                shells,
                TaskMonitors::default(),
                None,
                None,
                None,
                None,
                None,
                Some(pending),
                acp_exited,
            ));
            let (reply, response) = oneshot::channel();
            quiesce.send(make_request(reply)).unwrap();
            tokio::time::timeout(std::time::Duration::from_secs(5), async {
                loop {
                    if gate.state.lock().unwrap().draining {
                        break;
                    }
                    tokio::task::yield_now().await;
                }
            })
            .await
            .expect("coordinator must pause new admissions while draining");
            assert!(matches!(
                events.try_send(RuntimeEvent::Warning {
                    message: "dropped-while-draining".into(),
                }),
                Err(mpsc::error::TrySendError::Full(_))
            ));
            let waiting_sender = events.clone();
            let waiting_send = mj_core::runtime::spawn(async move {
                waiting_sender
                    .send(RuntimeEvent::Warning {
                        message: "after-refusal".into(),
                    })
                    .await
            });
            held_permit.send(RuntimeEvent::SessionStarted {
                native_session_id: "native".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            });
            let (answer, _guard) =
                tokio::time::timeout(std::time::Duration::from_secs(5), response)
                    .await
                    .unwrap()
                    .unwrap();
            assert!(matches!(
                answer,
                RelayResponseBody::Error {
                    error: RelayProtocolError {
                        code: RelayErrorCode::InvalidState,
                        ..
                    }
                }
            ));
            tokio::time::timeout(std::time::Duration::from_secs(5), waiting_send)
                .await
                .expect("paused async sender must resume after refusal")
                .unwrap()
                .unwrap();
            events
                .try_send(RuntimeEvent::Warning {
                    message: "try-send-resumed".into(),
                })
                .unwrap();
            coordinator.abort();
            let _ = coordinator.await;
            return;
        }
        // mode == "mutation": holding a mutation guard while emitting a runtime
        // event must never deadlock even when quiescence had paused admission.
        let held_permit = events.reserve().await.unwrap();
        let gate = received.gate.as_ref().unwrap().clone();
        let coordinator = mj_core::runtime::spawn(run_relay_coordinator_with_quiesce(
            relay.clone(),
            received,
            wakes,
            commands,
            shells,
            TaskMonitors::default(),
            None,
            None,
            None,
            None,
            None,
            Some(pending),
            acp_exited,
        ));
        let (reply, response) = oneshot::channel();
        quiesce.send(make_request(reply)).unwrap();
        tokio::time::timeout(std::time::Duration::from_secs(5), async {
            loop {
                if gate.state.lock().unwrap().draining {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        let mutation_guard = relay.mutation_gate.try_enter().unwrap();
        let sender_under_mutation = events.clone();
        let mutation_relay = relay.clone();
        let mutation_task = mj_core::runtime::spawn(async move {
            let _guard = mutation_guard;
            sender_under_mutation
                .send(RuntimeEvent::TerminalStarted {
                    terminal_id: "term-1".into(),
                    command: "true".into(),
                    started_at_ms: 1,
                })
                .await
                .unwrap();
            mutation_relay
                .write(|state| state.spoil_checkpoint_cut().unwrap())
                .await;
        });
        drop(held_permit);
        tokio::time::timeout(std::time::Duration::from_secs(5), mutation_task)
            .await
            .expect("mutation guard holder sending an event must not deadlock")
            .unwrap();
        let (answer, _guard) = tokio::time::timeout(std::time::Duration::from_secs(5), response)
            .await
            .unwrap()
            .unwrap();
        assert!(matches!(
            answer,
            RelayResponseBody::Error {
                error: RelayProtocolError {
                    code: RelayErrorCode::InvalidState,
                    ..
                }
            }
        ));
        coordinator.abort();
        let _ = coordinator.await;
    }

    fn submit(relay: &Arc<RelayCell>, command_id: &str, command: RelayCommand) {
        let command_id = command_id.to_owned();
        let response = relay.write_blocking(move |state| {
            state.handle(mj_core::relay::RelayRequestEnvelope {
                request_id: command_id.clone(),
                protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
                request: mj_core::relay::RelayRequest::Submit {
                    command_id,
                    command,
                },
            })
        });
        assert!(matches!(
            response.body,
            mj_core::relay::RelayResponseBody::Ok {
                payload: mj_core::relay::RelayResponsePayload::Accepted { .. }
            }
        ));
    }

    async fn ready(events: &mpsc::Sender<RuntimeEvent>) {
        events
            .send(RuntimeEvent::SessionStarted {
                native_session_id: "native".into(),
                resumed: false,
                execution_mode: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
            })
            .await
            .unwrap();
        events
            .send(RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            })
            .await
            .unwrap();
    }

    async fn consumed(
        events: &mpsc::Sender<RuntimeEvent>,
        owner: &mj_core::runtime::JoinHandle<Result<()>>,
    ) {
        while events.capacity() < events.max_capacity() && !owner.is_finished() {
            tokio::task::yield_now().await;
        }
    }

    async fn applied(
        events: &mpsc::Sender<RuntimeEvent>,
        relay: &Arc<RelayCell>,
        owner: &mj_core::runtime::JoinHandle<Result<()>>,
    ) {
        // A journaled marker proves the coordinator finished every earlier event.
        let frontier = relay.read(|state| state.latest_ordinal()).await;
        events
            .send(RuntimeEvent::Notice {
                message: "test barrier".into(),
            })
            .await
            .unwrap();
        loop {
            let seen = relay
                .read(move |state| {
                    state
                        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .any(|event| {
                            event.ordinal > frontier
                                && matches!(&event.observation, RelayObservation::Notice { message } if message == "test barrier")
                        })
                })
                .await;
            if seen {
                return;
            }
            assert!(
                !owner.is_finished(),
                "coordinator exited before applying events"
            );
            tokio::task::yield_now().await;
        }
    }

    // Hard-won: 4cb21a5d8 review: the actor's startup deadline could fail a harness that became ready during its write
    // Hard-won: b2b727583: startup events and paused deadlines raced the relay writer.
    #[tokio::test(start_paused = true)]
    async fn harness_startup_ready_and_expiry_have_one_outcome() {
        #[derive(Clone, Copy, Debug, PartialEq, Eq)]
        enum Arrival {
            ReadyThenClear,
            ReadyThenRestart,
            ExpiryFirst,
            ReadyQueuedAtExpiry,
            BatchedRestart,
            CheckpointExpiry,
            CheckpointReady,
            CloseAtReleasedCut,
            AdvancesThenStalls,
        }
        let allowance = mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT;
        for arrival in [
            Arrival::ReadyThenClear,
            Arrival::ReadyThenRestart,
            Arrival::ExpiryFirst,
            Arrival::ReadyQueuedAtExpiry,
            Arrival::BatchedRestart,
            Arrival::CheckpointExpiry,
            Arrival::CheckpointReady,
            Arrival::CloseAtReleasedCut,
            Arrival::AdvancesThenStalls,
        ] {
            let temp = tempfile::tempdir().unwrap();
            let relay = Arc::new(RelayCell::new(
                DurableRelay::open(temp.path(), "startup-race", "1.0.0").unwrap(),
            ));
            relay
                .write(|state| state.set_turn_verdict_harness(HarnessKind::Codex))
                .await;
            let checkpoint = if matches!(
                arrival,
                Arrival::CheckpointExpiry | Arrival::CheckpointReady | Arrival::CloseAtReleasedCut
            ) {
                submit(
                    &relay,
                    "startup-cut",
                    RelayCommand::BeginCheckpoint {
                        reason: None,
                        preserves_uncertain_steering: false,
                    },
                );
                relay
                    .write(|state| state.dispatch_preparation_lifecycle())
                    .await
                    .unwrap();
                Some(
                    relay
                        .read(|state| state.operational_state().checkpoint_ready.unwrap())
                        .await,
                )
            } else {
                None
            };
            if arrival == Arrival::CloseAtReleasedCut {
                // A Close sealed at the cut, whose barrier the controller then
                // released. The coordinator claims the Close only once the
                // session is configured, so it stays pending.
                // Hard-won: #1617: a pending Close kept the open deadline from ever firing.
                submit(
                    &relay,
                    "close-at-cut",
                    RelayCommand::Close {
                        barrier_command_id: "startup-cut".into(),
                        expected: checkpoint.clone().unwrap(),
                    },
                );
                submit(
                    &relay,
                    "release-close-cut",
                    RelayCommand::CompleteCheckpoint {
                        barrier_command_id: "startup-cut".into(),
                    },
                );
                assert!(
                    relay
                        .read(|state| state.close_pending() && !state.worker_writes_held())
                        .await
                );
            }
            let sealed_frontier = relay.read(|state| state.latest_ordinal()).await;
            let startup = HarnessStartup::new();
            let (events, received) = mpsc::channel(16);
            let (wake, wakes) = mpsc::channel(1);
            let (commands, mut requests) = mpsc::channel(1);
            let (shell_events, _shell_received) = mpsc::channel(1);
            let shells = crate::user_shell::UserShellRegistry::new(
                temp.path().to_owned(),
                BTreeMap::new(),
                shell_events,
            );
            if arrival == Arrival::CheckpointReady {
                // Readiness arrived before expiry while the cut held writes;
                // the owner cannot process that queued prefix until release.
                ready(&events).await;
            }
            tokio::time::advance(match arrival {
                Arrival::ReadyThenClear | Arrival::ReadyThenRestart | Arrival::BatchedRestart => {
                    allowance - std::time::Duration::from_secs(1)
                }
                Arrival::ReadyQueuedAtExpiry => allowance,
                Arrival::AdvancesThenStalls => allowance / 2,
                _ => allowance + std::time::Duration::from_secs(1),
            })
            .await;
            if arrival == Arrival::ReadyQueuedAtExpiry {
                submit(
                    &relay,
                    "initial-prompt",
                    RelayCommand::Prompt {
                        prompt: vec!["queued before startup".into()],
                    },
                );
            }
            if matches!(
                arrival,
                Arrival::ReadyThenClear
                    | Arrival::ReadyThenRestart
                    | Arrival::ReadyQueuedAtExpiry
                    | Arrival::BatchedRestart
            ) {
                // Already received readiness wins an uncommitted expiry,
                // including a tie, to avoid failing a usable harness.
                ready(&events).await;
            }
            if arrival == Arrival::BatchedRestart {
                events
                    .send(RuntimeEvent::HarnessRestarting {
                        reload: None,
                        message: "restart".into(),
                    })
                    .await
                    .unwrap();
            }
            if arrival == Arrival::CheckpointReady {
                submit(
                    &relay,
                    "release-startup-cut",
                    RelayCommand::CompleteCheckpoint {
                        barrier_command_id: "startup-cut".into(),
                    },
                );
            }
            let mut coordinator = mj_core::runtime::spawn(run_relay_coordinator(
                relay.clone(),
                received,
                wakes,
                commands,
                shells,
                TaskMonitors::default(),
                None,
                None,
                Some(startup),
                None,
                None,
            ));
            let mut expiry_result = None;
            match arrival {
                Arrival::AdvancesThenStalls => {
                    let initialized = || RuntimeEvent::Connected {
                        agent_name: None,
                        agent_version: None,
                        protocol_version: Some(agent_client_protocol::schema::ProtocolVersion::V1),
                        capabilities: Some(Box::default()),
                        agent_info: None,
                        steering_supported: None,
                    };
                    let opened = || RuntimeEvent::SessionStarted {
                        native_session_id: "native".into(),
                        resumed: false,
                        execution_mode: None,
                        native_continuity_lost: false,
                        replaced_unused_native_session_id: None,
                    };
                    let before_deadline = allowance - std::time::Duration::from_secs(1);
                    events.send(initialized()).await.unwrap();
                    applied(&events, &relay, &coordinator).await;
                    tokio::time::advance(before_deadline).await;
                    assert!(!coordinator.is_finished());
                    events.send(opened()).await.unwrap();
                    applied(&events, &relay, &coordinator).await;
                    tokio::time::advance(before_deadline).await;
                    assert!(!coordinator.is_finished());
                    // Neither a stale phase nor a duplicate opening extends the stall window.
                    events.send(initialized()).await.unwrap();
                    events.send(opened()).await.unwrap();
                    applied(&events, &relay, &coordinator).await;
                    tokio::time::advance(std::time::Duration::from_secs(1)).await;
                    expiry_result = Some(
                        tokio::time::timeout(std::time::Duration::from_millis(1), &mut coordinator)
                            .await
                            .expect("repeated milestones extended the deadline"),
                    );
                }
                Arrival::CheckpointExpiry => {
                    events
                        .send(RuntimeEvent::Connected {
                            agent_name: None,
                            agent_version: None,
                            protocol_version: None,
                            capabilities: None,
                            agent_info: None,
                            steering_supported: None,
                        })
                        .await
                        .unwrap();
                    consumed(&events, &coordinator).await;
                    {
                        // Hard-won: 8d32fbf09 review: expiry wrote faults through a held checkpoint cut.
                        let (held, ordinal) = relay
                            .read(|state| (state.worker_writes_held(), state.latest_ordinal()))
                            .await;
                        assert!(held);
                        assert_eq!(ordinal, checkpoint.unwrap().ordinal);
                        assert!(!coordinator.is_finished());
                    }
                    submit(
                        &relay,
                        "release-startup-cut",
                        RelayCommand::CompleteCheckpoint {
                            barrier_command_id: "startup-cut".into(),
                        },
                    );
                    submit(
                        &relay,
                        "handoff-checkpoint",
                        RelayCommand::BeginCheckpoint {
                            reason: None,
                            preserves_uncertain_steering: false,
                        },
                    );
                    wake.send(()).await.unwrap();
                }
                Arrival::BatchedRestart => {
                    applied(&events, &relay, &coordinator).await;
                    tokio::time::advance(allowance - std::time::Duration::from_secs(1)).await;
                    tokio::task::yield_now().await;
                    assert!(
                        !coordinator.is_finished(),
                        "batched replacement gets a fresh deadline"
                    );
                    tokio::time::advance(std::time::Duration::from_secs(1)).await;
                }
                // A pending Close does not hold the deadline: it would wait
                // forever for a session that never opens.
                Arrival::ExpiryFirst | Arrival::CloseAtReleasedCut => {}
                _ => {
                    while !relay
                        .read(|state| state.operational_state().native_session_is_ready())
                        .await
                    {
                        assert!(
                            !coordinator.is_finished(),
                            "queued readiness was lost: {arrival:?}"
                        );
                        tokio::task::yield_now().await;
                    }
                    if arrival == Arrival::ReadyQueuedAtExpiry {
                        assert!(
                            matches!(tokio::time::timeout(std::time::Duration::from_secs(1), requests.recv()).await.expect("initial prompt dispatched after queued readiness").unwrap(),
                            CommandRequest::Prompt { request_id, .. } if request_id == "initial-prompt")
                        );
                    }
                    tokio::time::advance(allowance * 2).await;
                    tokio::task::yield_now().await;
                    // Hard-won: a09de965f review: an overdue timer discarded readiness queued behind a cut.
                    assert!(!coordinator.is_finished(), "{arrival:?}");
                    if matches!(
                        arrival,
                        Arrival::ReadyQueuedAtExpiry | Arrival::CheckpointReady
                    ) {
                        coordinator.abort();
                        assert!(coordinator.await.unwrap_err().is_cancelled());
                        continue;
                    }
                    if arrival == Arrival::ReadyThenClear {
                        submit(&relay, "clear-startup", RelayCommand::ClearContext);
                        wake.send(()).await.unwrap();
                        assert!(matches!(requests.recv().await,
                            Some(CommandRequest::ClearContext { request_id }) if request_id == "clear-startup"));
                    }
                    events
                        .send(if arrival == Arrival::ReadyThenClear {
                            RuntimeEvent::ContextClearing {
                                request_id: "clear-startup".into(),
                            }
                        } else {
                            RuntimeEvent::HarnessRestarting {
                                reload: None,
                                message: "restart".into(),
                            }
                        })
                        .await
                        .unwrap();
                    applied(&events, &relay, &coordinator).await;
                    tokio::time::advance(allowance).await;
                }
            }
            // Expiry ends the worker with the typed failure its exit record
            // carries; no relay stays served without a harness.
            let result = match expiry_result {
                Some(result) => result,
                None => coordinator.await,
            };
            let error = result.unwrap().unwrap_err();
            let failure = error
                .downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()
                .unwrap_or_else(|| panic!("untyped startup expiry for {arrival:?}: {error:#}"));
            assert!(
                failure.message.contains("300s") && failure.message.contains("Restart agent"),
                "{arrival:?}: {failure:?}"
            );
            assert!(
                !relay
                    .read(|state| state.operational_state().native_session_is_ready())
                    .await
            );
            assert!(
                events
                    .send(RuntimeEvent::SessionConfigured {
                        config_options: Vec::new()
                    })
                    .await
                    .is_err()
            );
            if arrival == Arrival::CloseAtReleasedCut {
                // Nothing is journaled behind the seal; the next worker finishes the Close.
                let (ordinal, close) = relay
                    .read(|state| (state.latest_ordinal(), state.close_pending()))
                    .await;
                assert_eq!(ordinal, sealed_frontier);
                assert!(close);
            }
            if arrival == Arrival::ReadyThenClear {
                drop(relay);
                let replay = DurableRelay::open(temp.path(), "startup-race", "1.0.0").unwrap();
                // Hard-won: da28ee0bd review: startup expiry stranded a dispatched clear InFlight.
                assert_eq!(
                    replay
                        .events_after(0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST)
                        .unwrap()
                        .iter()
                        .filter(|event| matches!(&event.observation,
                        RelayObservation::CommandInterrupted { command_id, message, .. }
                        if command_id == "clear-startup" && message.contains("Restart agent")))
                        .count(),
                    1
                );
            }
        }
    }
}

#[cfg(all(test, unix))]
mod antigravity_tests;

#[cfg(all(test, unix))]
mod staged_reload_tests {
    use super::*;
    use mj_core::relay::{
        InPlaceReloadPhase, RelayErrorDetail, RelayRequest, RelayRequestEnvelope, RelayResponseBody,
    };
    use mj_core::worker_launch::ReloadCandidateManifest;

    fn request(request: RelayRequest) -> RelayRequestEnvelope {
        RelayRequestEnvelope {
            request_id: "reload-test".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request,
        }
    }

    fn setup(root: &Path) -> (Arc<RelayCell>, WorkerLaunchConfig, String) {
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(root, "session-1", "1.0.0").unwrap(),
        ));
        let store = relay.write_blocking(|state| {
            state
                .record_observation(RelayObservation::SessionOpened {
                    native_session_id: "native".into(),
                    native_continuity_lost: false,
                    resumed: false,
                    replaced_unused_native_session_id: None,
                })
                .unwrap();
            state
                .record_observation(RelayObservation::SessionConfigured {
                    config_options: Vec::new(),
                })
                .unwrap();
            state.set_acp_ready(true);
            state.operational_state().store_id.clone().unwrap()
        });
        let home = root.join("home");
        std::fs::create_dir(&home).unwrap();
        std::fs::write(home.join("config.toml"), "source profile").unwrap();
        for name in [
            "launch.json",
            "ownership.json",
            "acp-supervisor.json",
            "current-git-setup",
        ] {
            std::fs::write(root.join(name), format!("source {name}")).unwrap();
        }
        let mut launch = crate::worker_runtime::relay_tests::launch_config(home.to_str().unwrap());
        launch.cwd = root.to_owned();
        launch.session_id = "session-1".into();
        launch.accepted_reload_operation_id = Some("move".into());
        launch.write(&root.join("launch.json")).unwrap();
        std::fs::write(root.join("ownership.json"), serde_json::to_vec(&serde_json::json!({
            "version":3, "session_id":"session-1", "profile_id":"source", "bundle_id":"bundle", "target_template_id":"target",
        })).unwrap()).unwrap();
        (relay, launch, store)
    }

    fn stage(root: &Path, launch: &WorkerLaunchConfig, store: &str) {
        let candidate = root.join("reload-candidates/candidate");
        std::fs::create_dir_all(candidate.join("profile")).unwrap();
        std::fs::write(
            candidate.join("profile/config.toml"),
            "model = \"destination\"\n",
        )
        .unwrap();
        launch.write(&candidate.join("launch.json")).unwrap();
        std::fs::write(candidate.join("ownership.json"), serde_json::to_vec(&serde_json::json!({
            "version":3, "session_id":"session-1", "profile_id":"destination", "bundle_id":"bundle", "target_template_id":"target",
        })).unwrap()).unwrap();
        let manifest = ReloadCandidateManifest {
            operation_id: "move".into(),
            expected_store_id: store.into(),
            candidate_id: "candidate".into(),
            harness: launch.harness,
            target_profile_home: launch.harness_home.to_string_lossy().into_owned(),
            clear_paths: vec!["config.toml".into()],
            protected_paths: Vec::new(),
            shared_login: None,
            clear_github_token: false,
        };
        std::fs::write(
            candidate.join("manifest.json"),
            serde_json::to_vec(&manifest).unwrap(),
        )
        .unwrap();
    }

    fn hold(relay: &Arc<RelayCell>, store: &str) {
        let store = store.to_owned();
        let response = relay.write_blocking(move |state| {
            state.handle(request(RelayRequest::HoldInPlaceMoveDispatch {
                operation_id: "move".into(),
                expected_store_id: store,
            }))
        });
        assert!(matches!(response.body, RelayResponseBody::Ok { .. }));
    }

    fn live_bytes(root: &Path) -> Vec<Vec<u8>> {
        [
            "launch.json",
            "ownership.json",
            "acp-supervisor.json",
            "current-git-setup",
            "home/config.toml",
        ]
        .map(|name| std::fs::read(root.join(name)).unwrap())
        .into()
    }

    #[tokio::test]
    async fn reload_and_memory_requests_share_the_replica_permit() {
        use mj_core::relay::ProjectMemoryTransferAction;
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path();
        let (_relay, mut launch, store) = setup(root);
        let memory = crate::worker_runtime::ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: root.join("home/projects/replica/memory"),
            baseline_root: root.join("home/projects/replica/.hel-memory-baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        std::fs::create_dir_all(&memory.root).unwrap();
        std::fs::write(memory.root.join("note.md"), "retained").unwrap();
        launch.project_memory = Some(memory.clone());
        stage(root, &launch, &store);
        let pending = mj_core::worker_launch::PendingInPlaceReload {
            operation_id: "move".into(),
            expected_store_id: store,
            candidate_id: "candidate".into(),
            git_setup_name: None,
        };
        super::super::super::reload_commit::commit_pending_reload(root, &pending).unwrap();
        // Queue reload first, then a relay request while the baseline is absent.
        // The request must resolve its endpoint only after reload publishes it.
        let endpoint = ProjectMemoryEndpoint::new(None);
        let held = endpoint.io.clone().acquire_owned().await.unwrap();
        let reload_requested = endpoint.reload_io_requested.notified();
        let reload = mj_core::runtime::spawn(apply_reload_with_project_memory(
            endpoint.clone(),
            root.to_owned(),
            pending,
            Some(memory.clone()),
        ));
        reload_requested.await;
        let request_endpoint = endpoint.clone();
        let requested = endpoint.io_requested.notified();
        let response = mj_core::runtime::spawn(async move {
            requests::project_memory_response(
                request(RelayRequest::ProjectMemoryTransfer {
                    action: ProjectMemoryTransferAction::BeginTurnSnapshot {
                        absorbed: None,
                        head_version: mj_core::project_memory::ProjectMemorySnapshot::default()
                            .version(),
                    },
                }),
                &request_endpoint,
                &mut Default::default(),
                "session-1",
                Default::default(),
                CancellationToken::new(),
                None,
            )
            .await
            .unwrap()
        });
        requested.await;
        assert!(!memory.baseline_root.exists());
        assert!(!reload.is_finished());
        assert!(!response.is_finished());
        drop(held);
        reload.await.unwrap().unwrap();
        let response = response.await.unwrap();
        assert!(
            matches!(response.body, RelayResponseBody::Ok { .. }),
            "{response:?}"
        );
        assert!(memory.baseline_root.join("note.md").exists());
        assert_eq!(
            std::fs::read_to_string(memory.root.join("note.md")).unwrap(),
            "retained"
        );
    }

    #[test]
    fn reload_commit_wal_rename_is_postcommit_even_when_relay_persistence_fails() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path();
        let (relay, launch, store) = setup(root);
        stage(root, &launch, &store);
        hold(&relay, &store);
        let pending = mj_core::worker_launch::PendingInPlaceReload {
            operation_id: "move".into(),
            expected_store_id: store,
            candidate_id: "candidate".into(),
            git_setup_name: None,
        };
        super::super::super::reload_commit::commit_pending_reload(root, &pending).unwrap();
        assert!(relay.read_blocking(|state| state.committed_reload_operation().is_none()));
        // Simulate failure persisting Committed, before the WAL directory sync.
        relay.write_blocking(|r| r.inject_commit_write_fault());
        let resolution =
            reload_failure_resolution_blocking(&relay, "post-rename sync failure".into()).unwrap();
        assert!(matches!(
            resolution,
            crate::acp::ReloadResolution::FailedAfterCommit(_)
        ));
        assert!(
            root.join(mj_core::worker_launch::PENDING_RELOAD_FILE)
                .exists()
        );
        assert!(root.join("reload-candidates/candidate").is_dir());
        assert!(
            startup_failure("post-commit failure".into())
                .is::<mj_core::relay::WorkerHarnessStartupFailure>()
        );
    }

    #[tokio::test]
    async fn reload_commit_refused_busy_wrong_store_and_private_preparation_leave_live_files_intact()
     {
        for reason in ["busy", "store", "preparation"] {
            let dir = tempfile::tempdir().unwrap();
            let (relay, mut launch, store) = setup(dir.path());
            if reason == "busy" {
                let submitted = relay
                    .write(|state| {
                        state.handle(request(RelayRequest::Submit {
                            command_id: "cmd-active".into(),
                            command: RelayCommand::Prompt {
                                prompt: vec![
                                    agent_client_protocol::v1::schema::ContentBlock::from(
                                        "active turn",
                                    ),
                                ],
                            },
                        }))
                    })
                    .await;
                assert!(
                    matches!(submitted.body, RelayResponseBody::Ok { .. }),
                    "{submitted:?}"
                );
                assert_eq!(
                    relay
                        .write(|state| state.claim_pending_commands(true))
                        .await
                        .unwrap()
                        .len(),
                    1
                );
            }
            hold(&relay, &store);
            if reason == "preparation" {
                launch.bridge_command = dir.path().join("missing-bridge");
            }
            let expected = if reason == "store" {
                "wrong-store"
            } else {
                &store
            };
            stage(dir.path(), &launch, expected);
            let before = live_bytes(dir.path());
            let (commands, mut received) = mpsc::channel(1);
            let response = restart_harness_in_place_response(
                request(RelayRequest::RestartHarnessInPlace {
                    operation_id: "move".into(),
                    expected_store_id: expected.into(),
                    candidate_id: Some("candidate".into()),
                    launch_config: Box::new(launch.clone()),
                }),
                Some(&commands),
                &relay,
                &SharedCredentials::new(super::super::super::credential_endpoint(&launch)),
                dir.path(),
                &SharedSubagents::default(),
                None,
            )
            .await;
            assert!(
                matches!(response.body, RelayResponseBody::Error { .. }),
                "{reason}: {response:?}"
            );
            assert!(received.try_recv().is_err());
            assert_eq!(live_bytes(dir.path()), before, "{reason}");
        }
    }

    #[tokio::test]
    async fn reload_commit_retry_reports_in_progress_after_candidate_was_consumed() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path();
        let (relay, launch, store) = setup(root);
        hold(&relay, &store);
        stage(root, &launch, &store);
        let store_copy = store.clone();
        relay
            .write(move |state| state.admit_in_place_harness_restart("move", &store_copy))
            .await
            .unwrap();
        let pending = mj_core::worker_launch::PendingInPlaceReload {
            operation_id: "move".into(),
            expected_store_id: store.clone(),
            candidate_id: "candidate".into(),
            git_setup_name: None,
        };
        crate::worker_runtime::reload_commit::commit_pending_reload(root, &pending).unwrap();
        let store_copy = store.clone();
        relay
            .write(move |state| state.mark_in_place_harness_committed("move", &store_copy))
            .await
            .unwrap();
        crate::worker_runtime::reload_commit::apply_committed_reload(root, &pending).unwrap();
        let _writer =
            PreparationWriter::try_acquire(&relay.preparation_writer, "accepted reload".into())
                .unwrap();
        let before = live_bytes(root);
        let (commands, mut received) = mpsc::channel(1);
        for active_commands in [Some(&commands), None] {
            let response = restart_harness_in_place_response(
                request(RelayRequest::RestartHarnessInPlace {
                    operation_id: "move".into(),
                    expected_store_id: store.clone(),
                    candidate_id: Some("candidate".into()),
                    launch_config: Box::new(launch.clone()),
                }),
                active_commands,
                &relay,
                &SharedCredentials::new(super::super::super::credential_endpoint(&launch)),
                root,
                &SharedSubagents::default(),
                None,
            )
            .await;
            let RelayResponseBody::Error { error } = response.body else {
                panic!("expected in-progress reload")
            };
            assert_eq!(error.code, RelayErrorCode::InvalidState);
            assert!(
                matches!(error.detail, Some(RelayErrorDetail::ReloadInProgress { operation_id }) if operation_id == "move")
            );
        }
        assert_eq!(live_bytes(root), before);
        assert!(received.try_recv().is_err());
    }

    #[tokio::test]
    async fn reload_commit_session_fault_returns_typed_failure_and_worker_startup_exit() {
        let dir = tempfile::tempdir().unwrap();
        let root = dir.path().to_owned();
        let (relay, launch, store) = setup(&root);
        hold(&relay, &store);
        stage(&root, &launch, &store);
        let (commands, mut received) = mpsc::channel(1);
        let actor_relay = relay.clone();
        let actor_root = root.clone();
        let actor = mj_core::runtime::spawn(async move {
            let CommandRequest::ReloadLaunchConfig {
                on_restart,
                resolved,
                ..
            } = received.recv().await.unwrap()
            else {
                panic!("reload expected")
            };
            let (reload, applied) = HarnessReload::new(*on_restart.unwrap());
            let (events, event_rx) = mpsc::channel(1);
            let mut event_rx = event_rx.into();
            let mut shells = crate::user_shell::UserShellRegistry::new(
                actor_root.clone(),
                BTreeMap::new(),
                events,
            );
            let mut configuration = SessionConfiguration::Ready;
            let mut startup = HarnessStartup::new();
            observe_and_record(
                &actor_relay,
                &mut BTreeMap::new(),
                RuntimeEvent::HarnessRestarting {
                    message: "reload".into(),
                    reload: Some(reload),
                },
                &mut event_rx,
                &mut Default::default(),
                &mut configuration,
                &mut shells,
                &mut TaskMonitors::default(),
                None,
                Some(&mut startup),
                None,
            )
            .await
            .unwrap();
            assert!(applied.await.unwrap().unwrap().is_some());
            assert!(configuration == SessionConfiguration::OpeningReload);
            let failure = record_runtime_event_with_startup(
                &actor_relay,
                &mut BTreeMap::new(),
                RuntimeEvent::SessionFault {
                    message: "replacement failed to open".into(),
                },
                &mut configuration,
                None,
                Some(&mut startup),
            )
            .unwrap_err();
            assert!(
                failure
                    .downcast_ref::<mj_core::relay::WorkerHarnessStartupFailure>()
                    .is_some()
            );
            resolved
                .send(
                    reload_failure_resolution_blocking(&actor_relay, failure.to_string()).unwrap(),
                )
                .unwrap();
            assert_eq!(
                std::fs::read(actor_root.join("home/config.toml")).unwrap(),
                b"model = \"destination\"\n"
            );
        });
        let response = restart_harness_in_place_response(
            request(RelayRequest::RestartHarnessInPlace {
                operation_id: "move".into(),
                expected_store_id: store,
                candidate_id: Some("candidate".into()),
                launch_config: Box::new(launch.clone()),
            }),
            Some(&commands),
            &relay,
            &SharedCredentials::new(super::super::super::credential_endpoint(&launch)),
            &root,
            &SharedSubagents::default(),
            None,
        )
        .await;
        actor.await.unwrap();
        let RelayResponseBody::Error { error } = response.body else {
            panic!("expected post-commit failure")
        };
        assert_eq!(error.code, RelayErrorCode::Internal);
        assert!(
            matches!(error.detail, Some(RelayErrorDetail::ReloadFailedAfterCommit { operation_id }) if operation_id == "move")
        );
        assert!(matches!(
            relay
                .read(|state| state
                    .operational_state()
                    .in_place_move_hold
                    .unwrap()
                    .reload_phase)
                .await,
            Some(InPlaceReloadPhase::FailedAfterCommit { .. })
        ));
    }
}

#[cfg(all(test, unix))]
mod reload_boot_tests {
    use super::*;

    // Hard-won: in-place Move: boot configuration promoted a terminal reload failure.
    #[tokio::test]
    async fn failed_after_commit_survives_boot_and_later_error_response() {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
        let store = relay.operational_state().store_id.unwrap();
        relay.handle(mj_core::relay::RelayRequestEnvelope {
            request_id: "hold".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request: mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch {
                operation_id: "move".into(),
                expected_store_id: store.clone(),
            },
        });
        relay
            .mark_in_place_harness_failed_after_commit("move", &store, "original failure".into())
            .unwrap();
        drop(relay);
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap(),
        ));
        let mut configuration = SessionConfiguration::Opening;
        record_runtime_event_with_startup(
            &relay,
            &mut BTreeMap::new(),
            RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            },
            &mut configuration,
            None,
            Some(&mut HarnessStartup::new()),
        )
        .unwrap();
        let hold =
            relay.read_blocking(|state| state.operational_state().in_place_move_hold.unwrap());
        assert!(!hold.harness_restarted);
        assert!(
            matches!(hold.reload_phase, Some(mj_core::relay::InPlaceReloadPhase::FailedAfterCommit { ref message }) if message == "original failure")
        );
        let response =
            super::super::reload_error_response(&relay, "move", "later error".into()).await;
        let mj_core::relay::RelayResponseBody::Error { error } = response else {
            panic!("expected error")
        };
        assert_eq!(error.message, "original failure");
        assert!(matches!(
            error.detail,
            Some(mj_core::relay::RelayErrorDetail::ReloadFailedAfterCommit { .. })
        ));
        let hold =
            relay.read_blocking(|state| state.operational_state().in_place_move_hold.unwrap());
        assert!(
            matches!(hold.reload_phase, Some(mj_core::relay::InPlaceReloadPhase::FailedAfterCommit { ref message }) if message == "original failure")
        );
    }

    #[test]
    fn reload_commit_ready_after_boot_settles_the_durable_hold() {
        let root = tempfile::tempdir().unwrap();
        let mut relay = DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
        let store = relay.operational_state().store_id.clone().unwrap();
        relay.handle(mj_core::relay::RelayRequestEnvelope {
            request_id: "hold".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request: mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch {
                operation_id: "move".into(),
                expected_store_id: store.clone(),
            },
        });
        relay
            .mark_in_place_harness_committed("move", &store)
            .unwrap();
        drop(relay);
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap(),
        ));
        let mut configuration = SessionConfiguration::Opening;
        record_runtime_event_with_startup(
            &relay,
            &mut BTreeMap::new(),
            RuntimeEvent::SessionConfigured {
                config_options: Vec::new(),
            },
            &mut configuration,
            None,
            Some(&mut HarnessStartup::new()),
        )
        .unwrap();
        let hold =
            relay.read_blocking(|state| state.operational_state().in_place_move_hold.unwrap());
        assert!(hold.harness_restarted);
        assert!(matches!(
            hold.reload_phase,
            Some(mj_core::relay::InPlaceReloadPhase::Started)
        ));
    }
}

#[cfg(all(test, unix))]
mod live_sync_ref_tests {
    use super::*;
    use mj_checkpoint::archive::{GitCommand, GitCommandRunner, SystemGit};

    fn git(path: &std::path::Path, args: &[&str]) {
        let output = SystemGit
            .run(
                path,
                &GitCommand {
                    arguments: args.iter().map(Into::into).collect(),
                    ..Default::default()
                },
            )
            .unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[tokio::test]
    async fn live_sync_reports_ref_changes_after_tool_completions() {
        let temp = tempfile::tempdir().unwrap();
        let repo = temp.path().join("repo");
        std::fs::create_dir(&repo).unwrap();
        git(&repo, &["init", "-q"]);
        git(
            &repo,
            &[
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.com",
                "commit",
                "--allow-empty",
                "-qm",
                "initial",
            ],
        );
        let relay = Arc::new(RelayCell::new(
            DurableRelay::open(
                temp.path().join("relay"),
                "018f9dd2-a3b4-7c8d-9000-123456789abc",
                "1",
            )
            .unwrap(),
        ));
        let mut changes = relay.git_ref_changes.subscribe();
        let monitor = RefMonitor::start(repo.clone(), &relay);
        let completed = RuntimeEvent::SessionUpdate {
            update: serde_json::json!({
                "sessionUpdate": "tool_call_update", "toolCallId": "one", "status": "completed"
            }),
        };
        assert!(tool_call_finished(&completed));
        monitor.tool_finished();
        tokio::time::timeout(std::time::Duration::from_secs(10), changes.changed())
            .await
            .unwrap()
            .unwrap();
        changes.borrow_and_update();
        git(&repo, &["branch", "new-ref"]);
        monitor.tool_finished();
        tokio::time::timeout(std::time::Duration::from_secs(10), changes.changed())
            .await
            .unwrap()
            .unwrap();
    }
}
