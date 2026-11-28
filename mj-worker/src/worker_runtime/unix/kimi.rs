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

    fn detach(&mut self) {
        self.native_session_id = None;
        self.follower = None;
        self.consecutive_failures = 0;
        self.retry_at = tokio::time::Instant::now();
        self.last_warning = None;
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
                self.follower = Some(follower);
                self.consecutive_failures = 0;
                self.retry_at = tokio::time::Instant::now() + KIMI_TASK_POLL_INTERVAL;
                self.last_warning = None;
                // Published under one relay lock, turn changes before the task
                // level: a driverless opener and the task termination that
                // caused it can be in one snapshot, and no reader may observe
                // "background tasks empty, no turn" between them.
                let mut state = relay.lock().expect("relay state lock poisoned");
                state.kimi_native_turns_changed(&native_turns)?;
                state.kimi_native_agents_changed(&snapshot.native_agents)?;
                state.kimi_background_tasks_changed(
                    snapshot.tasks,
                    snapshot.provider_tool_ids,
                    snapshot.observed_task_ids,
                )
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
/// `prompt_turn` is the turn an earlier poll already saw this prompt open.
/// Once a different turn replaces it the prompt's turn ended, and a successor
/// is already visible; there is deliberately no wait for a successor that has
/// not appeared, because Kimi opens it only after the background task ends.
async fn await_turn_end(
    monitor: &mut KimiTaskMonitor,
    relay: &Arc<RelayCell>,
    started: i64,
    even_if_unjournalled: bool,
    prompt_turn: Option<&acp::KimiNativeTurn>,
) -> Result<()> {
    for _ in 0..KIMI_TURN_END_POLLS {
        let current = monitor.prompt_turn_since(started);
        if prompt_turn.is_some_and(|prompt| {
            !current
                .as_ref()
                .is_some_and(|turn| prompt.is_same_turn(turn))
        }) {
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
            let started = relay
                .lock()
                .expect("relay state lock poisoned")
                .operational_state()
                .active_prompt
                .map(|prompt| prompt.started_at_ms);
            let Some(started) = started else {
                return Ok(());
            };
            // The turn this prompt opened, when an earlier poll already saw
            // it; captured before the boundary refresh so an opener that
            // replaces it there is recognized as the successor.
            let prompt_turn = monitor.prompt_turn_since(started);
            monitor.refresh(relay, true).await?;
            await_turn_end(monitor, relay, started, true, prompt_turn.as_ref()).await?;
            if let Some(native) = monitor
                .follower
                .as_ref()
                .and_then(|follower| follower.turn_diagnostic_since(started))
            {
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
            let started = relay
                .lock()
                .expect("relay state lock poisoned")
                .operational_state()
                .active_prompt
                .filter(|prompt| prompt.command_id == *request_id)
                .map(|prompt| prompt.started_at_ms);
            // The turn this prompt opened, when an earlier poll already saw
            // it; captured before the boundary refresh so an opener that
            // replaces it there is recognized as the successor.
            let prompt_turn = started.and_then(|started| monitor.prompt_turn_since(started));
            monitor.refresh(relay, true).await?;
            // The last step's usage can still be in flight when the prompt
            // response arrives; the turn end follows every record of the turn.
            if let Some(started) = started {
                let unanswered = stop_reason == mj_core::acp::PROMPT_UNANSWERED_STOP_REASON;
                await_turn_end(monitor, relay, started, unanswered, prompt_turn.as_ref()).await?;
            }
            // The ACP prompt response carries no usage, so the native records
            // are the only report of what the turn spent (#1064).
            if usage.is_none()
                && let Some(native) =
                    started.and_then(|started| monitor.follower.as_ref()?.turn_usage_since(started))
            {
                *usage = Some(native);
            }
            if let Some(native) = started
                .and_then(|started| monitor.follower.as_ref()?.turn_diagnostic_since(started))
            {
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
