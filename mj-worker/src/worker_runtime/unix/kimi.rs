use super::*;

pub(crate) const KIMI_TASK_POLL_INTERVAL: std::time::Duration =
    std::time::Duration::from_millis(500);

pub(crate) const KIMI_TASK_MAX_RETRY_DELAY: std::time::Duration = std::time::Duration::from_secs(8);

/// Bounded wait for the wire record that closes a finished turn.
pub(crate) const KIMI_TURN_END_POLL_INTERVAL: std::time::Duration =
    std::time::Duration::from_millis(100);
pub(crate) const KIMI_TURN_END_POLLS: u32 = 5;

pub(crate) struct KimiTaskMonitor {
    home: std::result::Result<PathBuf, String>,
    native_session_id: Option<String>,
    follower: Option<acp::KimiWireFollower>,
    consecutive_failures: u32,
    retry_at: tokio::time::Instant,
    last_warning: Option<String>,
    /// Native turn changes, fresh task terminations, and the latest actual
    /// task level observed before the relay recorded `SessionOpened`. Feeding
    /// turns earlier lets `session_setup` refuse the start and lose the turn,
    /// so the journal changes wait for the first event after the session opens.
    startup_scan: Option<StartupScan>,
    /// The native turn the active prompt owns and the final usage/diagnostic
    /// observed for it, retained after a successor replaces it.
    prompt_tracking: Option<PromptNativeTurn>,
}

/// One follower scan held back until the relay records `SessionOpened`.
#[derive(Default)]
struct StartupScan {
    turns: Vec<acp::KimiNativeTurn>,
    /// `task.terminated` ids, including tasks that started and ended between
    /// scans and therefore appear in no task-level snapshot.
    terminations: Vec<String>,
    /// The latest actual native task level. Published immediately while it
    /// waits, and re-applied with the held turns so the relay's level-diff
    /// reconciliation sees the notification turns that answer terminations.
    snapshot: Option<acp::KimiTaskSnapshot>,
}

/// Publish one Kimi scan in the order the relay reconciles it.
///
/// The native turns come first so a notification turn records which settled
/// task it answers; then the follower's fresh terminations; then the actual
/// native agent and task levels, whose diff merges both. The caller holds the
/// relay lock, so the whole scan is one serialized decision.
fn apply_kimi_scan(
    state: &mut DurableRelay,
    turns: &[acp::KimiNativeTurn],
    terminations: Vec<String>,
    snapshot: acp::KimiTaskSnapshot,
) -> Result<()> {
    state.kimi_native_turns_changed(turns)?;
    state.kimi_native_tasks_terminated(terminations)?;
    state.kimi_native_agents_changed(&snapshot.native_agents)?;
    state.kimi_background_tasks_changed(
        snapshot.tasks,
        snapshot.provider_tool_ids,
        snapshot.observed_task_ids,
    )
}

/// The prompt-owned native turn while a prompt runs or its boundary is decided.
struct PromptNativeTurn {
    command_id: String,
    started_at_ms: i64,
    turn: Option<acp::KimiNativeTurn>,
    usage: Option<mj_core::usage::TokenUsage>,
    diagnostic: Option<mj_core::diagnostic::TurnDiagnostic>,
}

impl KimiTaskMonitor {
    pub(crate) fn new(home: std::result::Result<PathBuf, String>) -> Self {
        Self {
            home,
            native_session_id: None,
            follower: None,
            consecutive_failures: 0,
            retry_at: tokio::time::Instant::now(),
            last_warning: None,
            startup_scan: None,
            prompt_tracking: None,
        }
    }

    /// Start (or keep) tracking the native turn the active prompt owns.
    fn ensure_prompt_tracking(&mut self, command_id: &str, started_at_ms: i64) {
        let same = self.prompt_tracking.as_ref().is_some_and(|tracking| {
            tracking.command_id == command_id && tracking.started_at_ms == started_at_ms
        });
        if !same {
            self.prompt_tracking = Some(PromptNativeTurn {
                command_id: command_id.to_owned(),
                started_at_ms,
                turn: None,
                usage: None,
                diagnostic: None,
            });
        }
    }

    /// Store the relay-owned prompt identity and its final usage/diagnostic.
    ///
    /// `identity` is the relay's attribution decision, queried under the same
    /// lock that applied this scan; no timestamp heuristic participates. A
    /// reclassification (`None`, or a different owned turn) clears the data so
    /// a deferred or notification turn can never donate its quota failure.
    fn capture_prompt_turn_data(&mut self, identity: Option<acp::KimiNativeTurn>) {
        let Some(follower) = self.follower.as_ref() else {
            return;
        };
        let Some(tracking) = self.prompt_tracking.as_mut() else {
            return;
        };
        let Some(identity) = identity else {
            tracking.turn = None;
            tracking.usage = None;
            tracking.diagnostic = None;
            return;
        };
        if !tracking
            .turn
            .as_ref()
            .is_some_and(|turn| turn.is_same_turn(&identity))
        {
            tracking.turn = Some(identity.clone());
            tracking.usage = None;
            tracking.diagnostic = None;
        }
        // A still-current turn has the freshest state; a turn a successor
        // replaced in this scan only survives in the follower's retained final
        // view, which carries the diagnostic the stale open view lacks.
        if let Some(turn) = follower.turn_for(&identity) {
            tracking.turn = Some(turn);
        }
        if let Some(usage) = follower.turn_usage_for(&identity) {
            tracking.usage = Some(usage);
        }
        if let Some(diagnostic) = tracking
            .turn
            .as_ref()
            .and_then(|turn| turn.diagnostic.clone())
        {
            tracking.diagnostic = Some(diagnostic);
        }
    }

    fn prompt_turn(&self) -> Option<acp::KimiNativeTurn> {
        self.prompt_tracking.as_ref()?.turn.clone()
    }

    fn prompt_diagnostic(&self) -> Option<mj_core::diagnostic::TurnDiagnostic> {
        self.prompt_tracking.as_ref()?.diagnostic.clone()
    }

    /// Take the prompt's final native data, but only for the prompt that just
    /// reached its boundary.
    fn take_prompt_turn_data(&mut self, command_id: &str) -> Option<PromptNativeTurn> {
        if self
            .prompt_tracking
            .as_ref()
            .is_some_and(|tracking| tracking.command_id == command_id)
        {
            self.prompt_tracking.take()
        } else {
            None
        }
    }

    /// Publish native turns held back until the relay had recorded the opened
    /// session. Called before the event that records readiness and releases
    /// queued prompts, so a startup notification turn is open first.
    fn flush_startup_scan(&mut self, relay: &Arc<RelayCell>) -> Result<()> {
        let Some(held) = self.startup_scan.take() else {
            return Ok(());
        };
        if held.turns.is_empty() && held.terminations.is_empty() {
            return Ok(());
        }
        let mut state = relay.lock().expect("relay state lock poisoned");
        match held.snapshot {
            Some(snapshot) => apply_kimi_scan(&mut state, &held.turns, held.terminations, snapshot),
            // Every successful scan records its snapshot; keep the journal
            // changes even if an impossible older state has none.
            None => {
                state.kimi_native_turns_changed(&held.turns)?;
                state.kimi_native_tasks_terminated(held.terminations)
            }
        }
    }

    fn detach(&mut self) {
        self.native_session_id = None;
        self.follower = None;
        self.consecutive_failures = 0;
        self.retry_at = tokio::time::Instant::now();
        self.last_warning = None;
        self.startup_scan = None;
        self.prompt_tracking = None;
    }

    pub(crate) async fn attach(
        &mut self,
        native_session_id: String,
        relay: &Arc<RelayCell>,
    ) -> Result<()> {
        self.native_session_id = Some(native_session_id);
        self.follower = None;
        self.consecutive_failures = 0;
        self.retry_at = tokio::time::Instant::now();
        self.startup_scan = Some(StartupScan::default());
        self.prompt_tracking = None;
        self.refresh(relay, true).await
    }

    pub(crate) async fn refresh(&mut self, relay: &Arc<RelayCell>, force: bool) -> Result<()> {
        if self.native_session_id.is_none()
            || (!force && tokio::time::Instant::now() < self.retry_at)
        {
            return Ok(());
        }
        let home = match &self.home {
            Ok(home) => home.clone(),
            Err(error) => {
                return self
                    .record_failure(relay, anyhow::anyhow!("cannot locate Kimi home: {error}"));
            }
        };
        let native_session_id = self
            .native_session_id
            .clone()
            .expect("Kimi refresh is guarded by a native session id");
        let follower = self.follower.take();
        let scanned = mj_core::runtime::spawn_blocking(
            move || -> (Option<acp::KimiWireFollower>, Result<acp::KimiTaskSnapshot>) {
                let session_dir = match acp::resolve_kimi_session_dir(&home, &native_session_id) {
                    Ok(session_dir) => session_dir,
                    // Resolving or reading the journal can fail transiently.
                    // Return the follower so its cursor survives the failure;
                    // the next successful scan still sees the records written
                    // while access was broken.
                    Err(error) => return (follower, Err(error)),
                };
                let wire_path = session_dir.join("agents/main/wire.jsonl");
                let mut follower = match follower {
                    Some(follower) if follower.wire_path() == wire_path => follower,
                    other => match acp::KimiWireFollower::open(&wire_path) {
                        Ok(follower) => follower,
                        Err(error) => return (other, Err(error)),
                    },
                };
                let snapshot = match follower.refresh() {
                    Ok(acp::KimiWireRefresh::Updated(snapshot)) => snapshot,
                    Ok(acp::KimiWireRefresh::RescanRequired) => match follower.rescan() {
                        Ok(snapshot) => snapshot,
                        Err(error) => return (Some(follower), Err(error)),
                    },
                    Err(error) => return (Some(follower), Err(error)),
                };
                (Some(follower), Ok(snapshot))
            },
        )
        .await;
        match scanned {
            Ok((follower, Ok(snapshot))) => {
                let Some(mut follower) = follower else {
                    self.follower = None;
                    return Err(anyhow::anyhow!(
                        "Kimi scan finished without a follower to keep"
                    ));
                };
                // One scan can replace a turn and open the next one (Kimi
                // journals `turn.ended` and the deferred prompt's `turn.prompt`
                // together). The batch is what proves the new turn opened even
                // when it has already ended by the time this scan runs.
                let native_turns = follower.take_turn_batch();
                let task_terminations = follower.take_task_terminations();
                self.follower = Some(follower);
                self.consecutive_failures = 0;
                self.retry_at = tokio::time::Instant::now() + KIMI_TASK_POLL_INTERVAL;
                self.last_warning = None;
                // Published under one relay lock, turn changes before the task
                // level: a driverless opener and the task termination that
                // caused it can be in one snapshot, and no reader may observe
                // "background tasks empty, no turn" between them.
                let (active_prompt, prompt_identity) = {
                    let mut state = relay.lock().expect("relay state lock poisoned");
                    if let Some(held) = self.startup_scan.as_mut() {
                        // The relay has not recorded SessionOpened yet, so its
                        // `session_setup` gate would refuse a harness turn and
                        // the scan's opener would be lost. Hold the journal
                        // changes with the actual level; publishing the level
                        // now keeps background work visible while it waits, and
                        // the flush re-applies the same level after the turns
                        // so the relay reconciles answered terminations.
                        held.turns.extend(native_turns);
                        held.terminations.extend(task_terminations);
                        held.snapshot = Some(snapshot.clone());
                        apply_kimi_scan(&mut state, &[], Vec::new(), snapshot)?;
                    } else {
                        apply_kimi_scan(&mut state, &native_turns, task_terminations, snapshot)?;
                    }
                    (
                        state
                            .operational_state()
                            .active_prompt
                            .map(|prompt| (prompt.command_id, prompt.started_at_ms)),
                        state.kimi_prompt_native_turn(),
                    )
                };
                if let Some((command_id, started_at_ms)) = active_prompt {
                    self.ensure_prompt_tracking(&command_id, started_at_ms);
                    self.capture_prompt_turn_data(prompt_identity);
                }
                Ok(())
            }
            Ok((follower, Err(error))) => {
                // A transient resolve/read failure keeps the last good cursor,
                // so a turn that ends, or opens and ends, while access is
                // broken is still reported by the next successful scan.
                // Rotation still takes the follower's own rescan path, and a
                // malformed record still fails closed.
                self.follower = follower;
                self.record_failure(relay, error)
            }
            Err(error) => {
                // The blocking task panicked and its owned follower is gone.
                self.follower = None;
                self.record_failure(
                    relay,
                    anyhow::anyhow!("Kimi background task scan stopped: {error}"),
                )
            }
        }
    }

    fn record_failure(&mut self, relay: &Arc<RelayCell>, error: anyhow::Error) -> Result<()> {
        // The caller decides whether the follower survives the failure: a
        // transient journal error keeps it, a lost blocking task cannot.
        self.consecutive_failures = self.consecutive_failures.saturating_add(1);
        let exponent = self.consecutive_failures.saturating_sub(1).min(4);
        let delay = KIMI_TASK_POLL_INTERVAL
            .checked_mul(1_u32 << exponent)
            .unwrap_or(KIMI_TASK_MAX_RETRY_DELAY)
            .min(KIMI_TASK_MAX_RETRY_DELAY);
        self.retry_at = tokio::time::Instant::now() + delay;
        let message = format!(
            "Kimi background task tracking is unavailable; worker replacement is blocked: {error:#}"
        );
        let mut relay = relay.lock().expect("relay state lock poisoned");
        relay.kimi_background_tasks_unavailable()?;
        if self.last_warning.as_deref() != Some(&message) {
            relay.record_observation(RelayObservation::Warning {
                message: message.clone(),
            })?;
            self.last_warning = Some(message);
        }
        Ok(())
    }
}

/// Wait, briefly, for the journal record that closes the turn of a prompt
/// started at `started`.
///
/// Kimi flushes its records asynchronously, so they can trail the ACP prompt
/// response. Normally the wait lasts only while Kimi is journalling the turn,
/// so a build that journals no turns costs nothing. A prompt that ended with
/// no session updates also waits for a turn not journalled yet: an early
/// failure, such as a refused login, is exactly when the whole turn can still
/// be in flight (#1132).
///
/// The tracked prompt turn is the relay's own attribution for this prompt,
/// refreshed under the relay lock on every scan. It is deliberately not
/// recovered from journal timestamps: a notification or deferred turn must
/// never be mistaken for this prompt's own turn. Once the relay reclassifies
/// it away from the prompt its boundary is no longer ours to wait for, and no
/// successor time window is invented.
async fn await_turn_end(
    monitor: &mut KimiTaskMonitor,
    relay: &Arc<RelayCell>,
    even_if_unjournalled: bool,
) -> Result<()> {
    let mut tracked_seen = monitor.prompt_turn().is_some();
    for _ in 0..KIMI_TURN_END_POLLS {
        match monitor.prompt_turn() {
            Some(turn) if turn.ended => break,
            Some(_) => {}
            None if tracked_seen => break,
            None if !even_if_unjournalled => break,
            None => {}
        }
        tokio::time::sleep(KIMI_TURN_END_POLL_INTERVAL).await;
        monitor.refresh(relay, true).await?;
        tracked_seen |= monitor.prompt_turn().is_some();
    }
    // Ingest records that are already visible at the boundary (a held
    // successor opener, a replacement batch, a failure). This reads only; it
    // never waits for a successor turn to be written.
    monitor.refresh(relay, true).await
}

pub(crate) async fn prepare_kimi_runtime_event(
    monitor: &mut Option<KimiTaskMonitor>,
    relay: &Arc<RelayCell>,
    event: &mut RuntimeEvent,
) -> Result<()> {
    let Some(monitor) = monitor.as_mut() else {
        return Ok(());
    };
    // A turn batch observed before SessionOpened is held back. The next event
    // is prepared after the relay recorded SessionOpened, and before that event
    // can release queued prompts, so flush it now.
    if !matches!(
        event,
        RuntimeEvent::SessionStarted { .. }
            | RuntimeEvent::HarnessRestarting { .. }
            | RuntimeEvent::Stopped
    ) {
        monitor.flush_startup_scan(relay)?;
    }
    match event {
        RuntimeEvent::SessionStarted {
            native_session_id, ..
        } => monitor.attach(native_session_id.clone(), relay).await,
        RuntimeEvent::SessionConfigured { .. } => monitor.refresh(relay, true).await,
        // The ACP runtime says this before it finishes a prompt that ended
        // with no session updates. When Kimi journalled a failure for that
        // turn, the failure is what happened, and it is what the person and
        // the credential sync need to read (#1132).
        RuntimeEvent::Warning { message }
            if message.contains(mj_core::acp::PROMPT_EMPTY_RESPONSE_MARKER) =>
        {
            let prompt = relay
                .lock()
                .expect("relay state lock poisoned")
                .operational_state()
                .active_prompt
                .map(|prompt| (prompt.command_id, prompt.started_at_ms));
            let Some((command_id, started)) = prompt else {
                return Ok(());
            };
            monitor.ensure_prompt_tracking(&command_id, started);
            monitor.refresh(relay, true).await?;
            await_turn_end(monitor, relay, true).await?;
            if let Some(native) = monitor.prompt_diagnostic() {
                *message = format!("prompt failed: {}", native.message);
            }
            Ok(())
        }
        RuntimeEvent::PromptFinished {
            request_id,
            stop_reason,
            usage,
            diagnostic,
        } => {
            let prompt = relay
                .lock()
                .expect("relay state lock poisoned")
                .operational_state()
                .active_prompt
                .filter(|prompt| prompt.command_id == *request_id)
                .map(|prompt| (prompt.command_id, prompt.started_at_ms));
            if let Some((command_id, started)) = &prompt {
                monitor.ensure_prompt_tracking(command_id, *started);
            }
            monitor.refresh(relay, true).await?;
            // The last step's usage can still be in flight when the prompt
            // response arrives; the turn end follows every record of the turn.
            if prompt.is_some() {
                let unanswered = stop_reason == mj_core::acp::PROMPT_UNANSWERED_STOP_REASON;
                await_turn_end(monitor, relay, unanswered).await?;
            }
            // Usage and a provider failure belong to the native turn this
            // prompt owned, never to the notification successor that may have
            // replaced it before the boundary refresh.
            let native = monitor.take_prompt_turn_data(request_id);
            // The ACP prompt response carries no usage, so the native records
            // are the only report of what the turn spent (#1064).
            if usage.is_none()
                && let Some(native) = native.as_ref().and_then(|native| native.usage.clone())
            {
                *usage = Some(native);
            }
            if let Some(native) = native.and_then(|native| native.diagnostic) {
                *stop_reason = if native.is_usage_limit() {
                    mj_core::diagnostic::QUOTA_STOP_REASON.into()
                } else {
                    "error".into()
                };
                *diagnostic = Some(native);
            }
            Ok(())
        }
        RuntimeEvent::HarnessRestarting { .. } | RuntimeEvent::Stopped => {
            monitor.detach();
            Ok(())
        }
        _ => Ok(()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::relay::test_support::submit_relay;
    use crate::relay::{
        BackgroundWorkPolicy, HarnessTurnPolicy, RELAY_EVENT_GENESIS_DIGEST, RelayCommandOutcome,
    };

    const SESSION: &str = "018f9dd2-a3b4-7c8d-9000-123456789abc";

    struct Fixture {
        _temp: tempfile::TempDir,
        home: PathBuf,
        wire: PathBuf,
    }

    fn fixture(wire: &str) -> Fixture {
        let temp = tempfile::tempdir().unwrap();
        let home = temp.path().join("kimi");
        let session = home.join("sessions/workspace").join(SESSION);
        let wire_path = session.join("agents/main/wire.jsonl");
        std::fs::create_dir_all(wire_path.parent().unwrap()).unwrap();
        std::fs::write(
            session.join("state.json"),
            serde_json::json!({"id":SESSION}).to_string(),
        )
        .unwrap();
        std::fs::write(
            home.join("session_index.jsonl"),
            format!(
                "{}\n",
                serde_json::json!({"sessionId":SESSION,"sessionDir":session})
            ),
        )
        .unwrap();
        std::fs::write(&wire_path, wire).unwrap();
        Fixture {
            _temp: temp,
            home,
            wire: wire_path,
        }
    }

    fn append(wire: &Path, records: &[serde_json::Value]) {
        use std::io::Write as _;
        let mut file = std::fs::OpenOptions::new().append(true).open(wire).unwrap();
        for record in records {
            writeln!(file, "{record}").unwrap();
        }
    }

    fn prompt_turn(id: u64, time: i64) -> serde_json::Value {
        serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":format!("msg_{id}"),"turnId":id,"trigger":"normal","time":time})
    }

    fn notification_turn(id: u64, time: i64) -> serde_json::Value {
        notification_turn_for("bash-1", id, time)
    }

    fn notification_turn_for(task_id: &str, id: u64, time: i64) -> serde_json::Value {
        serde_json::json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":task_id,"status":"completed","notificationId":format!("task:{task_id}:completed")},"promptId":format!("task:{task_id}:completed"),"turnId":id,"trigger":"notify","time":time})
    }

    fn turn_ended(id: u64, time: i64) -> serde_json::Value {
        serde_json::json!({"type":"turn.ended","agentId":"main","turnId":id,"reason":"completed","time":time})
    }

    fn turn_failed(id: u64, time: i64, message: &str) -> serde_json::Value {
        serde_json::json!({"type":"turn.ended","agentId":"main","turnId":id,"reason":"failed","error":{"message":message},"time":time})
    }

    fn turn_usage(time: i64, input: u64, output: u64) -> serde_json::Value {
        serde_json::json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":input,"output":output,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":time})
    }

    fn task_started(task_id: &str, time: i64) -> serde_json::Value {
        serde_json::json!({"type":"task.started","agentId":"main","info":{"taskId":task_id,"description":"background work","status":"running","detached":true,"startedAt":time,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":time})
    }

    fn task_terminated(task_id: &str, time: i64) -> serde_json::Value {
        serde_json::json!({"type":"task.terminated","agentId":"main","info":{"taskId":task_id,"description":"background work","status":"completed","detached":true,"kind":"process","agentId":"main","parentToolCallId":"call_bash"},"time":time})
    }

    fn prompt_command(text: &str) -> RelayCommand {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
        RelayCommand::Prompt {
            prompt: vec![ContentBlock::Text(TextContent::new(text))],
        }
    }

    fn event_count(relay: &Arc<RelayCell>, predicate: impl Fn(&RelayObservation) -> bool) -> usize {
        relay
            .lock()
            .unwrap()
            .events_after(0, RELAY_EVENT_GENESIS_DIGEST)
            .unwrap()
            .iter()
            .filter(|event| predicate(&event.observation))
            .count()
    }

    #[tokio::test]
    async fn a_startup_notification_turn_is_held_until_the_session_opens() {
        let fixture = fixture(&format!("{}\n", notification_turn(1, 1_000)));
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        durable
            .record_observation(RelayObservation::AgentInitialized {
                protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
                capabilities: Box::default(),
                agent_info: None,
                runtime: None,
            })
            .unwrap();
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));

        // The monitor attaches while the relay is still setting the session up.
        let mut started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut started)
            .await
            .unwrap();
        assert_eq!(
            monitor
                .as_ref()
                .unwrap()
                .startup_scan
                .as_ref()
                .map(|held| held.turns.len()),
            Some(1),
            "the startup scan captured the notification opener"
        );
        assert_eq!(
            event_count(&relay, |observation| matches!(
                observation,
                RelayObservation::HarnessTurnStarted { .. }
            )),
            0,
            "a batch fed during session setup must not be drained by a refused admission"
        );
        assert!(
            relay
                .lock()
                .unwrap()
                .operational_state()
                .harness_turn
                .is_none()
        );

        // The coordinator records the event (SessionOpened), then prepares
        // readiness; the held opener must be open before queued work can run.
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();
        assert!(
            monitor.as_ref().unwrap().startup_scan.is_none(),
            "the readiness event flushed the startup batch"
        );
        assert_eq!(
            event_count(&relay, |observation| matches!(
                observation,
                RelayObservation::HarnessTurnStarted { .. }
            )),
            1
        );
        assert!(
            relay
                .lock()
                .unwrap()
                .operational_state()
                .harness_turn
                .is_some()
        );
        // A prompt submitted after the flush cannot become the active prompt:
        // the startup notification turn already owns the boundary.
        submit_relay(
            &mut relay.lock().unwrap(),
            "startup-prompt",
            prompt_command("startup"),
        );
        assert!(
            relay
                .lock()
                .unwrap()
                .claim_pending_commands(true)
                .unwrap()
                .is_empty(),
            "the startup notification turn holds the queued prompt"
        );

        append(&fixture.wire, &[turn_ended(1, 1_010)]);
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        let claimed = relay.lock().unwrap().claim_pending_commands(true).unwrap();
        assert_eq!(claimed.len(), 1);
        assert_eq!(claimed[0].command_id, "startup-prompt");
    }

    #[tokio::test]
    async fn a_task_that_starts_and_ends_before_session_open_arms_the_window_after_flush() {
        let fixture = fixture("");
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        durable
            .record_observation(RelayObservation::AgentInitialized {
                protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
                capabilities: Box::default(),
                agent_info: None,
                runtime: None,
            })
            .unwrap();
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));
        let mut started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut started)
            .await
            .unwrap();

        // The task starts and terminates between two polls, so the task-level
        // snapshot never contains it; only the follower's fresh termination id
        // reports it. It is held until the session-opened event flushes.
        append(
            &fixture.wire,
            &[
                task_started("bash-between-scans", 1_000),
                task_terminated("bash-between-scans", 1_010),
            ],
        );
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        assert!(
            !mj_core::activity::turn_imminent(
                &relay.lock().unwrap().activity_facts(),
                mj_core::clock::epoch_millis()
            ),
            "a termination observed during setup must not be fed before SessionOpened"
        );

        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();
        assert!(
            relay
                .lock()
                .unwrap()
                .operational_state()
                .background_commands
                .is_empty(),
            "no task-level snapshot ever contained the task"
        );
        assert!(
            mj_core::activity::turn_imminent(
                &relay.lock().unwrap().activity_facts(),
                mj_core::clock::epoch_millis()
            ),
            "the flushed termination arms the notification-turn window"
        );
    }

    #[tokio::test]
    async fn a_startup_termination_answered_by_its_notification_turn_arms_no_window() {
        let fixture = fixture("");
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        durable
            .record_observation(RelayObservation::AgentInitialized {
                protocol_version: agent_client_protocol::schema::ProtocolVersion::V1,
                capabilities: Box::default(),
                agent_info: None,
                runtime: None,
            })
            .unwrap();
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));
        let mut started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut started)
            .await
            .unwrap();

        // This startup scan contains the task termination and the notification
        // turn that answers it. The flush must reconcile both with the actual
        // task level; otherwise the next normal refresh clears the answered id
        // and arms a stale 60 s window.
        append(
            &fixture.wire,
            &[
                task_started("bash-answered", 1_000),
                task_terminated("bash-answered", 1_010),
                notification_turn_for("bash-answered", 1, 1_011),
                turn_ended(1, 1_012),
            ],
        );
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        assert!(
            relay
                .lock()
                .unwrap()
                .activity_facts()
                .task_settled_at_ms
                .is_none(),
            "the held scan must not arm a window before the flush"
        );

        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();
        {
            let state = relay.lock().unwrap();
            assert!(
                state.operational_state().harness_turn.is_none(),
                "the startup notification turn opened and settled in the flush"
            );
            assert!(
                state.activity_facts().task_settled_at_ms.is_none(),
                "the notification turn answered its termination in the same flush"
            );
        }

        // The next normal scan clears the per-scan answered ids; it must not
        // resurrect the already answered termination as a new window.
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        let facts = relay.lock().unwrap().activity_facts();
        assert!(
            facts.task_settled_at_ms.is_none(),
            "an answered termination must not re-arm after the next refresh"
        );
        assert!(!mj_core::activity::turn_imminent(
            &facts,
            mj_core::clock::epoch_millis()
        ));
    }

    #[tokio::test]
    async fn a_notification_and_deferred_turn_donate_no_quota_to_the_prompt() {
        let fixture = fixture("");
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        durable
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        submit_relay(&mut durable, "quota-prompt", prompt_command("work"));
        assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
        let started = durable
            .operational_state()
            .active_prompt
            .unwrap()
            .started_at_ms;
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));
        monitor
            .as_mut()
            .unwrap()
            .attach(SESSION.into(), &relay)
            .await
            .unwrap();
        // Finish the startup handshake so later scans are live.
        let mut session_started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut session_started)
            .await
            .unwrap();
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            session_started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();

        // The first scan that sees native turns carries Kimi's ended
        // notification turn and a deferred normal/user opener, both with a
        // quota failure. Neither is the prompt's own turn: the relay holds
        // them as successors, so no diagnostic may reach the prompt.
        append(
            &fixture.wire,
            &[
                notification_turn(1, started + 1),
                turn_failed(1, started + 2, "Five-hour usage limit exceeded"),
                prompt_turn(2, started + 3),
                turn_failed(2, started + 4, "Five-hour usage limit exceeded"),
            ],
        );
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        assert!(
            monitor.as_ref().unwrap().prompt_diagnostic().is_none(),
            "a held successor must not donate a diagnostic to the prompt"
        );

        let mut event = RuntimeEvent::PromptFinished {
            request_id: "quota-prompt".into(),
            stop_reason: "end_turn".into(),
            usage: None,
            diagnostic: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
            .await
            .unwrap();
        let RuntimeEvent::PromptFinished {
            stop_reason,
            usage,
            diagnostic,
            ..
        } = &event
        else {
            panic!("prepare must keep the prompt event");
        };
        assert_eq!(stop_reason, "end_turn");
        assert!(usage.is_none());
        assert!(
            diagnostic.is_none(),
            "a held successor's quota failure must not become the prompt's"
        );
    }

    #[tokio::test]
    async fn a_transient_journal_access_failure_keeps_the_cursor_across_a_complete_turn() {
        let fixture = fixture("");
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));
        let mut session_started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut session_started)
            .await
            .unwrap();
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            session_started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();

        // A transient resolve failure must not drop the follower and its
        // cursor. A notification turn that opens and ends entirely while
        // access is broken is still live journal history for this worker.
        let index_path = fixture.home.join("session_index.jsonl");
        let index = std::fs::read(&index_path).unwrap();
        std::fs::remove_file(&index_path).unwrap();
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        assert!(
            monitor.as_ref().unwrap().follower.is_some(),
            "the last good cursor survives a transient journal access failure"
        );
        append(
            &fixture.wire,
            &[notification_turn(1, 1_000), turn_ended(1, 1_010)],
        );
        std::fs::write(&index_path, index).unwrap();
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();

        let relay = relay.lock().unwrap();
        let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
        assert_eq!(
            events
                .iter()
                .filter(|event| matches!(
                    event.observation,
                    RelayObservation::HarnessTurnStarted { .. }
                ))
                .count(),
            1,
            "the turn from the access gap opens a harness turn"
        );
        assert!(events.iter().any(|event| matches!(
            &event.observation,
            RelayObservation::HarnessTurnSettled {
                autonomous: Some(turn),
                origin: Some(origin),
                prompt_in_flight: false,
            } if origin == "kimi" && turn.stop_reason == "end_turn"
        )));
    }

    #[tokio::test]
    async fn prompt_usage_and_failure_stay_with_the_prompt_owned_turn() {
        let fixture = fixture("");
        let mut durable =
            DurableRelay::open(fixture._temp.path().join("relay"), SESSION, "1.0.0").unwrap();
        durable.set_background_work_policy(BackgroundWorkPolicy::KimiTasks);
        durable.set_harness_turn_policy(HarnessTurnPolicy::KimiNative);
        durable
            .record_observation(RelayObservation::SessionConfigured {
                config_options: Vec::new(),
            })
            .unwrap();
        submit_relay(&mut durable, "boundary-prompt", prompt_command("work"));
        assert_eq!(durable.claim_pending_commands(true).unwrap().len(), 1);
        let started = durable
            .operational_state()
            .active_prompt
            .unwrap()
            .started_at_ms;
        let relay = Arc::new(RelayCell::new(durable));
        let mut monitor = Some(KimiTaskMonitor::new(Ok(fixture.home.clone())));
        monitor
            .as_mut()
            .unwrap()
            .attach(SESSION.into(), &relay)
            .await
            .unwrap();
        // Finish the startup handshake so later scans are live.
        let mut session_started = RuntimeEvent::SessionStarted {
            native_session_id: SESSION.into(),
            resumed: false,
            execution_mode: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut session_started)
            .await
            .unwrap();
        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            session_started,
        )
        .unwrap();
        let mut configured = RuntimeEvent::SessionConfigured {
            config_options: Vec::new(),
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut configured)
            .await
            .unwrap();

        // An earlier poll already identifies the prompt's own turn as open, so
        // the boundary scan below only carries its final records; the stale
        // open view is not enough to recover either usage or the failure.
        append(&fixture.wire, &[prompt_turn(1, started + 1)]);
        monitor
            .as_mut()
            .unwrap()
            .refresh(&relay, true)
            .await
            .unwrap();
        assert_eq!(
            monitor
                .as_ref()
                .unwrap()
                .prompt_turn()
                .and_then(|turn| turn.id),
            Some(crate::acp::KimiNativeTurnId::Number(1)),
            "the prompt's own turn is tracked while it is open"
        );
        assert!(monitor.as_ref().unwrap().prompt_diagnostic().is_none());
        assert!(
            monitor
                .as_ref()
                .unwrap()
                .prompt_tracking
                .as_ref()
                .unwrap()
                .usage
                .is_none()
        );

        // The boundary scan ends the tracked prompt turn and opens (and ends)
        // Kimi's notification successor in the same append. Its different
        // usage and failure must not become the prompt's, and the prompt's own
        // final usage/failure must come from the retained replacement record.
        append(
            &fixture.wire,
            &[
                turn_usage(started + 2, 10, 2),
                turn_failed(1, started + 3, "prompt provider failure"),
                notification_turn(2, started + 4),
                turn_usage(started + 5, 700, 70),
                turn_failed(2, started + 6, "successor provider failure"),
            ],
        );
        let mut event = RuntimeEvent::PromptFinished {
            request_id: "boundary-prompt".into(),
            stop_reason: "end_turn".into(),
            usage: None,
            diagnostic: None,
        };
        prepare_kimi_runtime_event(&mut monitor, &relay, &mut event)
            .await
            .unwrap();
        let RuntimeEvent::PromptFinished {
            stop_reason,
            usage,
            diagnostic,
            ..
        } = &event
        else {
            panic!("prepare must keep the prompt event");
        };
        assert_eq!(stop_reason, "error");
        assert_eq!(usage.as_ref().unwrap().output_tokens, 2);
        assert_eq!(
            diagnostic.as_ref().unwrap().message,
            "prompt provider failure"
        );

        crate::worker_runtime::record_runtime_event(
            &relay,
            &mut std::collections::BTreeMap::new(),
            event,
        )
        .unwrap();
        let relay = relay.lock().unwrap();
        let events = relay.events_after(0, RELAY_EVENT_GENESIS_DIGEST).unwrap();
        assert!(events.iter().any(|event| matches!(
            &event.observation,
            RelayObservation::CommandCompleted {
                outcome:
                    RelayCommandOutcome::Prompt {
                        usage: Some(usage),
                        diagnostic: Some(diagnostic),
                        ..
                    },
                ..
            } if usage.output_tokens == 2 && diagnostic.message == "prompt provider failure"
        )));
    }
}
