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

    /// The prompt-owned main-agent turn that started at or after
    /// `started_at_ms`. Kimi's own notification turns are never prompt-owned:
    /// one opening while a prompt waits is a successor, not that prompt's turn.
    fn prompt_turn_since(&self, started_at_ms: i64) -> Option<acp::KimiNativeTurn> {
        self.follower
            .as_ref()?
            .current_turn()
            .filter(|turn| turn.started_at_ms >= started_at_ms && !turn.notification)
    }

    /// Start (or keep) tracking the native turn the active prompt owns.
    fn track_prompt(&mut self, command_id: &str, started_at_ms: i64) {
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
        self.capture_prompt_turn_data();
    }

    /// Read the current or just-replaced prompt turn's final data from the
    /// follower. Called after every successful scan, so the data survives the
    /// successor opener that replaces the turn before the boundary refresh.
    fn capture_prompt_turn_data(&mut self) {
        let Some(follower) = self.follower.as_ref() else {
            return;
        };
        let Some(tracking) = self.prompt_tracking.as_mut() else {
            return;
        };
        if tracking.turn.is_none() {
            tracking.turn = follower
                .last_scan_prompt_turn_since(tracking.started_at_ms)
                .or_else(|| {
                    follower.current_turn().filter(|turn| {
                        turn.started_at_ms >= tracking.started_at_ms && !turn.notification
                    })
                });
        }
        let Some(identity) = tracking.turn.clone() else {
            return;
        };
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
        let scanned = mj_core::runtime::spawn_blocking(move || -> Result<_> {
            let session_dir = acp::resolve_kimi_session_dir(&home, &native_session_id)?;
            let wire_path = session_dir.join("agents/main/wire.jsonl");
            let mut follower = match follower {
                Some(follower) if follower.wire_path() == wire_path => follower,
                _ => acp::KimiWireFollower::open(wire_path)?,
            };
            let snapshot = match follower.refresh()? {
                acp::KimiWireRefresh::Updated(snapshot) => snapshot,
                acp::KimiWireRefresh::RescanRequired => follower.rescan()?,
            };
            Ok((follower, snapshot))
        })
        .await;
        match scanned {
            Ok(Ok((mut follower, snapshot))) => {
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
                let active_prompt = {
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
                    state
                        .operational_state()
                        .active_prompt
                        .map(|prompt| (prompt.command_id, prompt.started_at_ms))
                };
                if let Some((command_id, started_at_ms)) = active_prompt {
                    self.track_prompt(&command_id, started_at_ms);
                }
                Ok(())
            }
            Ok(Err(error)) => self.record_failure(relay, error),
            Err(error) => self.record_failure(
                relay,
                anyhow::anyhow!("Kimi background task scan stopped: {error}"),
            ),
        }
    }

    fn record_failure(&mut self, relay: &Arc<RelayCell>, error: anyhow::Error) -> Result<()> {
        self.follower = None;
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
/// The tracked prompt turn is the identity an earlier poll (or the boundary
/// refresh) already saw this prompt own. Once a different turn replaces it the
/// prompt's turn ended, and a successor is already visible; there is
/// deliberately no wait for a successor that has not appeared, because Kimi
/// opens it only after the background task ends.
async fn await_turn_end(
    monitor: &mut KimiTaskMonitor,
    relay: &Arc<RelayCell>,
    started: i64,
    even_if_unjournalled: bool,
) -> Result<()> {
    for _ in 0..KIMI_TURN_END_POLLS {
        let current = monitor.prompt_turn_since(started);
        if let Some(tracked) = monitor.prompt_turn()
            && !current
                .as_ref()
                .is_some_and(|turn| tracked.is_same_turn(turn))
        {
            break;
        }
        match current.as_ref().map(|turn| turn.ended) {
            Some(true) => break,
            None if !even_if_unjournalled => break,
            _ => {}
        }
        tokio::time::sleep(KIMI_TURN_END_POLL_INTERVAL).await;
        monitor.refresh(relay, true).await?;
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
            monitor.track_prompt(&command_id, started);
            monitor.refresh(relay, true).await?;
            await_turn_end(monitor, relay, started, true).await?;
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
                monitor.track_prompt(command_id, *started);
            }
            monitor.refresh(relay, true).await?;
            // The last step's usage can still be in flight when the prompt
            // response arrives; the turn end follows every record of the turn.
            if let Some((_, started)) = &prompt {
                let unanswered = stop_reason == mj_core::acp::PROMPT_UNANSWERED_STOP_REASON;
                await_turn_end(monitor, relay, *started, unanswered).await?;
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
