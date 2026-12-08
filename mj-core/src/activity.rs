//! The one answer to "is this session working, idle, or stalled".
//!
//! Every part of Mjolnir used to decide this for itself: the worker's idle
//! clock, the dashboard's activity column, the checkpoint gate, the
//! restart-readiness wait, the viewer's `chat_phase`, and the turn stall
//! watchdog. They read overlapping subsets of the same facts and disagreed,
//! and every bug in this area was one of them contradicting another.
//!
//! So there is one set of facts ([`ActivityFacts`]), one classifier
//! ([`classify`]), and one place each separate question is answered:
//!
//! * What is the session doing? [`classify`] returns an [`ActivityState`].
//! * Does it still own work that killing the worker would destroy?
//!   [`has_work_in_flight`].
//! * May a controller replace this worker? [`safe_to_replace`].
//! * May a routine checkpoint start now? [`routine_checkpoint_wait`].
//! * Would provider-owned work make a checkpoint cut wrong?
//!   [`checkpoint_blocker`], which is part of the answer above and is also
//!   asked alone while a barrier is held.
//! * Has the turn stopped responding? [`stall_verdict`].
//!
//! The worker produces the facts and publishes both them and the classified
//! state. Nothing else re-derives an answer; a consumer that only has the
//! state asks the state, and a consumer that has the facts asks the function.

use std::time::Duration;

use serde::{Deserialize, Serialize};

use crate::config::HarnessKind;
use crate::relay::RelayExecutionState;
use crate::state::MaterializedExecutionState;

pub mod eot_glide;
pub mod question_locator;
mod tools;
pub mod verdict;
pub use tools::{ForegroundOwner, InFlightToolCall, ToolsInFlight};

/// Every fact that bears on whether a session is working.
///
/// Built by the worker from its relay, and by the daemon from the operational
/// state a worker sent. Counts and timestamps rather than whole collections,
/// so building it on a render path is cheap and so this module does not have
/// to know the shape of anything it does not decide with.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActivityFacts {
    /// The durable execution flag folded from the event journal.
    pub execution: RelayExecutionState,
    /// When the prompt in flight started, while one is in flight.
    pub prompt_started_at_ms: Option<i64>,
    /// When the turn the harness started on its own began, while it is open.
    pub harness_turn_started_at_ms: Option<i64>,
    /// Start of the latest turn, retained until its background work settles.
    pub turn_started_at_ms: Option<i64>,
    /// Commands accepted and waiting behind the one in flight.
    pub queued_commands: usize,
    /// A steering request is still settling.
    #[serde(default)]
    pub steering_settling: bool,
    /// Tool calls the agent has open, oldest first.
    pub tools_in_flight: Vec<InFlightToolCall>,
    /// Oldest start among background commands and user shells.
    pub background_started_at_ms: Option<i64>,
    pub background_commands: usize,
    /// Oldest live task reported by Antigravity's native task tracker.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub antigravity_task_started_at_ms: Option<i64>,
    #[serde(default)]
    pub expected_continuation: Option<i64>,
    /// A generation-checked Jev inference; does not discharge owned work.
    #[serde(default)]
    pub inferred_idle_since_ms: Option<i64>,
    pub active_user_shells: usize,
    pub active_agent_terminals: usize,
    pub goal_active: bool,
    pub goal_running: bool,
    pub goal_pending_resume: bool,
    pub goal_decision: bool,
    pub goal_synchronized: bool,
    /// Whether the provider's task inventory is synchronized. Omitted when
    /// the worker does not track native background work for this harness.
    pub background_work_known: Option<bool>,
    /// Whether the worker has finished opening its ACP session. A worker too
    /// old to report it leaves this empty and is treated as ready.
    pub acp_ready: Option<bool>,
    /// This process serves recovered state without running a harness.
    pub checkpoint_only: bool,
    /// A checkpoint barrier is waiting to capture.
    pub checkpoint_barrier: bool,
    /// The worker has armed a capacity retry: it will submit a prompt of its
    /// own when the wait is up, so the session is not finished with its work.
    pub capacity_retry_armed: bool,
    /// When anything at all last arrived over ACP.
    pub last_acp_activity_at_ms: Option<i64>,
    /// When the step the agent is on began, while a step is in flight.
    pub current_step_started_at_ms: Option<i64>,
    /// Start of the current observed idle period, when the relay knows it.
    pub idle_since_ms: Option<i64>,
    /// When a background task the harness will follow up on last settled,
    /// while no turn has opened since. Claude Code answers every settled
    /// background command with a task-notification turn of its own; for
    /// [`IMMINENT_TURN_WINDOW_MS`] after the settle the session is treated as
    /// having a turn in flight, because the process facts lag the queue by a
    /// second or so and that second is when a worker upgrade killed a turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_settled_at_ms: Option<i64>,
    /// Jev's confident judgment of whether anyone still depends on the
    /// background commands and agent terminals the session holds. `Some(false)`
    /// lets a `sleep infinity` stop counting as work; `None` and `Some(true)`
    /// leave today's rule in force. Process-local, never restored.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background_needed: Option<bool>,
}

impl Default for ActivityFacts {
    /// A session with nothing happening. `RelayExecutionState` deliberately
    /// has no `Default` of its own — defaulting a wire enum to `Idle` is the
    /// mistake that made a running turn report itself as finished — so the
    /// only place that choice is made is here, for tests and for building
    /// facts field by field.
    fn default() -> Self {
        Self {
            execution: RelayExecutionState::Idle,
            prompt_started_at_ms: None,
            harness_turn_started_at_ms: None,
            turn_started_at_ms: None,
            queued_commands: 0,
            steering_settling: false,
            tools_in_flight: Vec::new(),
            background_started_at_ms: None,
            background_commands: 0,
            antigravity_task_started_at_ms: None,
            expected_continuation: None,
            inferred_idle_since_ms: None,
            active_user_shells: 0,
            active_agent_terminals: 0,
            goal_active: false,
            goal_running: false,
            goal_pending_resume: false,
            goal_decision: false,
            goal_synchronized: false,
            background_work_known: None,
            acp_ready: None,
            checkpoint_only: false,
            checkpoint_barrier: false,
            capacity_retry_armed: false,
            last_acp_activity_at_ms: None,
            current_step_started_at_ms: None,
            idle_since_ms: None,
            task_settled_at_ms: None,
            background_needed: None,
        }
    }
}

/// How long after a background task settles the session counts as having a
/// turn about to start. The observed gap between the settle and the harness
/// turn is one to three seconds; the window is generous because a missed
/// turn costs a person a restart and a bounded wait costs nothing.
pub const IMMINENT_TURN_WINDOW_MS: i64 = 60_000;

/// Whether a settled background task means a harness turn is about to open.
#[must_use]
pub fn turn_imminent(facts: &ActivityFacts, now_ms: i64) -> bool {
    facts.prompt_started_at_ms.is_none()
        && facts.harness_turn_started_at_ms.is_none()
        && facts.task_settled_at_ms.is_some_and(|settled| {
            (0..=IMMINENT_TURN_WINDOW_MS).contains(&now_ms.saturating_sub(settled))
        })
}

/// What a session is doing, at the granularity every part of Mjolnir agrees on.
///
/// Serialized internally tagged so it can be published inside the operational
/// state a worker sends. [`Self::Unrecognized`] is the forward-compatibility
/// landing place: a reader too old to know a variant a newer worker sends
/// deserializes it here rather than failing, which would drop the whole
/// snapshot. It is deliberately the cautious answer — never idle, always work
/// in flight — because the alternative is presenting a working session as
/// finished, which is the failure this module exists to prevent.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "kebab-case")]
pub enum ActivityState {
    /// Nobody can currently see the worker, so this is the last thing that was
    /// known about it. Never idle: a turn that outlives a daemon restart must
    /// not be reported as finished.
    Unknown {
        last_known: Box<ActivityState>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        since_ms: Option<i64>,
    },
    Closed,
    Closing,
    /// A turn is in flight: a prompt Mjolnir sent, or one the harness started.
    Turn {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        started_at_ms: Option<i64>,
        /// When anything last arrived from the harness over ACP. A reader
        /// subtracts it from the current time to get the silence age, which is
        /// the only evidence there is that a running turn may have stopped
        /// making progress. Older workers do not report it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        last_activity_at_ms: Option<i64>,
    },
    /// No turn boundary is open, but a tool call is running. Harnesses that
    /// mark no turn of their own are visible only this way.
    Tool {
        tool_call_id: String,
        started_at_ms: i64,
        /// See [`ActivityState::Turn::last_activity_at_ms`]. Silence during a
        /// tool call is ordinary: a long build sends no protocol traffic at
        /// all. It is reported because a reader may still want to see it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        last_activity_at_ms: Option<i64>,
    },
    /// Only work the agent left running behind it.
    Background {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        started_at_ms: Option<i64>,
    },
    /// The completed reply says unseen background work will resume the agent.
    /// This inference owns no work and never blocks worker replacement.
    Expecting {
        since_ms: i64,
    },
    /// A native goal is active; durable intent alone is not work in flight.
    Goal,
    /// The daemon is checking or waiting on a provider quota recovery. The wire
    /// value predates the rename and stays for older readers and writers.
    #[serde(rename = "checking-continuation")]
    CheckingQuota,
    /// The worker is waiting to resubmit a prompt the provider refused for
    /// capacity. Nothing is computing, but the session is not finished.
    Retry,
    Idle {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        since_ms: Option<i64>,
    },
    /// A state this build does not know. See the type documentation.
    #[serde(other)]
    Unrecognized,
}

impl Default for ActivityState {
    fn default() -> Self {
        Self::Idle { since_ms: None }
    }
}

impl ActivityState {
    /// The agent is idle, either observed or inferred after a completed reply.
    /// Recorded background tasks may remain; lifecycle callers must use the facts.
    ///
    /// An unknown or unrecognized state is never idle. Missing knowledge must
    /// not be presented as confirmed idleness.
    #[must_use]
    pub fn is_idle(&self) -> bool {
        matches!(self, Self::Idle { .. })
    }

    /// The agent is computing right now, as opposed to holding work that is
    /// merely not finished.
    #[must_use]
    pub fn is_working(&self) -> bool {
        self.is_computing(false, false)
    }

    /// Whether work can make progress while the foreground waits for input.
    #[must_use]
    pub fn is_computing(&self, waiting_for_input: bool, has_background: bool) -> bool {
        match self {
            Self::Turn { .. } | Self::Tool { .. } | Self::Unrecognized => {
                !waiting_for_input || has_background
            }
            Self::Background { .. } | Self::Closing => true,
            Self::Unknown { last_known, .. } => {
                last_known.is_computing(waiting_for_input, has_background)
            }
            Self::Expecting { .. }
            | Self::Idle { .. }
            | Self::Goal
            | Self::CheckingQuota
            | Self::Retry
            | Self::Closed => false,
        }
    }

    /// Whether this state alone means the session still owns work.
    ///
    /// Callers that hold the facts should ask [`has_work_in_flight`] instead,
    /// which also covers queued commands, open terminals and unsynchronized
    /// provider state. This is for a caller that has only a state.
    ///
    /// `Unknown` always counts, whatever was last known. A session nobody can
    /// see may have started a turn since, so replacing its worker or taking a
    /// checkpoint cut against it could destroy work. This does not block
    /// recovering a worker that is truly gone: that session reports `Closed`,
    /// not `Unknown`, because [`while_disconnected`] keeps the two apart.
    #[must_use]
    pub fn has_work_in_flight(&self) -> bool {
        !matches!(
            self,
            Self::Expecting { .. } | Self::Idle { .. } | Self::Goal | Self::Closed
        )
    }

    /// The four-valued phase the viewer and the API have always reported.
    ///
    /// An unknown state answers with what was last known, which is the whole
    /// point: a turn that spans a daemon restart keeps reporting `Running`
    /// instead of falling back to the default value of an enum.
    #[must_use]
    pub fn chat_phase(&self) -> RelayExecutionState {
        match self {
            Self::Closed => RelayExecutionState::Closed,
            Self::Closing => RelayExecutionState::Closing,
            Self::Turn { .. } | Self::Tool { .. } | Self::Unrecognized => {
                RelayExecutionState::Running
            }
            Self::Expecting { .. }
            | Self::Background { .. }
            | Self::Goal
            | Self::CheckingQuota
            | Self::Retry
            | Self::Idle { .. } => RelayExecutionState::Idle,
            Self::Unknown { last_known, .. } => last_known.chat_phase(),
        }
    }

    /// The last state actually observed, looking through `Unknown`.
    #[must_use]
    pub fn last_known(&self) -> &Self {
        match self {
            Self::Unknown { last_known, .. } => last_known.last_known(),
            other => other,
        }
    }

    /// When the harness last sent anything, while work is in flight.
    ///
    /// Only a `Turn` or a `Tool` carries this: silence means nothing about a
    /// session that is not running anything. An `Unknown` state answers with
    /// what was last known, so a session the daemon cannot see still reports
    /// the last activity it saw rather than pretending there was none.
    #[must_use]
    pub fn last_activity_at_ms(&self) -> Option<i64> {
        match self {
            Self::Turn {
                last_activity_at_ms,
                ..
            }
            | Self::Tool {
                last_activity_at_ms,
                ..
            } => *last_activity_at_ms,
            Self::Unknown { last_known, .. } => last_known.last_activity_at_ms(),
            _ => None,
        }
    }

    /// How long the harness has been silent while work is in flight.
    ///
    /// This is a fact, not a verdict. Mjolnir does not decide from it that a
    /// turn is dead — silence during a long build is ordinary, and guessing
    /// wrong destroys real work (#1020). It is published so a person or an
    /// orchestrator can see "running, nothing for eleven minutes" and choose
    /// what to do, and so the opt-in watchdog has one place to read it from.
    ///
    /// `None` when nothing is running, when the worker is too old to report
    /// the timestamp, or when the timestamp is in the future.
    #[must_use]
    pub fn silent_for_ms(&self, now_ms: i64) -> Option<u64> {
        let last = self.last_activity_at_ms()?;
        u64::try_from(now_ms.checked_sub(last)?).ok()
    }
}

/// How long the harness has been silent, from the facts rather than a state.
///
/// The same answer as [`ActivityState::silent_for_ms`], for a caller that
/// holds [`ActivityFacts`]. There is one rule and it lives here: silence is
/// only meaningful while something is in flight.
#[must_use]
pub fn silent_for_ms(facts: &ActivityFacts, now_ms: i64) -> Option<u64> {
    classify(facts).silent_for_ms(now_ms)
}

/// How long something took, in the coarsest unit that still tells the truth.
///
/// A bound shortened for a test trips in seconds, and reporting that as "about
/// 1 minute" makes the message read like a bug in itself.
#[must_use]
pub fn describe_duration(millis: u64) -> String {
    use crate::text::counted;
    let seconds = millis / 1_000;
    if seconds < 90 {
        return counted(seconds, "second", "seconds");
    }
    format!("about {}", counted(seconds / 60, "minute", "minutes"))
}

/// Below this, silence is ordinary and saying so is noise rather than news.
///
/// Every surface uses the same threshold so a turn does not read as quiet in
/// one place and ordinary in another.
pub const SILENCE_WORTH_REPORTING: Duration = Duration::from_secs(60);

/// The one phrase every surface uses for a running turn that has gone quiet.
///
/// `None` when nothing is running, when the worker is too old to report the
/// ACP clock, or when the session has been quiet for less than
/// [`SILENCE_WORTH_REPORTING`]. This is a report, not a verdict: a turn
/// waiting on a long build is silent and perfectly healthy.
#[must_use]
pub fn silence_note(state: &ActivityState, now_ms: i64) -> Option<String> {
    let silent_ms = state.silent_for_ms(now_ms)?;
    (silent_ms >= SILENCE_WORTH_REPORTING.as_millis() as u64)
        .then(|| format!("no harness activity for {}", describe_duration(silent_ms)))
}

/// What a session is doing, from everything known about it.
///
/// Pure: the same facts always give the same state, with no clock and no I/O,
/// so the transitions can be driven directly from a test.
#[must_use]
pub fn classify(facts: &ActivityFacts) -> ActivityState {
    match facts.execution {
        RelayExecutionState::Closed => return ActivityState::Closed,
        RelayExecutionState::Closing => return ActivityState::Closing,
        RelayExecutionState::Idle | RelayExecutionState::Running => {}
    }
    let turn_started_at_ms = facts
        .prompt_started_at_ms
        .or(facts.harness_turn_started_at_ms)
        .or(facts.turn_started_at_ms);
    // A bare `Running` flag is not on its own evidence of a turn: the durable
    // projection can lag behind a turn that has already ended, and presenting
    // a stale flag as live work is how a finished session came to look busy.
    // Something live has to corroborate it — a prompt, a turn the harness
    // opened, a step in flight, or a native goal actually running.
    let running_is_corroborated = facts.execution == RelayExecutionState::Running
        && (facts.current_step_started_at_ms.is_some() || facts.goal_running);
    if facts.prompt_started_at_ms.is_some() || facts.harness_turn_started_at_ms.is_some() {
        return ActivityState::Turn {
            started_at_ms: turn_started_at_ms,
            last_activity_at_ms: facts.last_acp_activity_at_ms,
        };
    }
    // A harness that marks no turn of its own is visible only through the
    // tool calls it has open, so those are a state in their own right, and a
    // named tool is a better answer than an unnamed turn.
    if let Some(tool) = facts.tools_in_flight.first() {
        return ActivityState::Tool {
            tool_call_id: tool.tool_call_id.clone(),
            started_at_ms: tool.started_at_ms,
            last_activity_at_ms: facts.last_acp_activity_at_ms,
        };
    }
    if facts.goal_running || running_is_corroborated {
        return ActivityState::Turn {
            started_at_ms: turn_started_at_ms,
            last_activity_at_ms: facts.last_acp_activity_at_ms,
        };
    }
    // A verdict about leftover processes cannot settle a native task.
    if let Some(started_at_ms) = facts.antigravity_task_started_at_ms {
        return ActivityState::Background {
            started_at_ms: Some(started_at_ms),
        };
    }
    if let Some(since_ms) = facts.inferred_idle_since_ms
        && facts.active_user_shells == 0
        && facts.queued_commands == 0
        && !facts.goal_active
        && !facts.goal_running
        && !facts.capacity_retry_armed
    {
        return ActivityState::Idle {
            since_ms: Some(since_ms),
        };
    }
    if (facts.background_commands > 0 && facts.background_needed != Some(false))
        || facts.active_user_shells > 0
    {
        return ActivityState::Background {
            started_at_ms: facts.background_started_at_ms,
        };
    }
    if let Some(since_ms) = facts.expected_continuation {
        return ActivityState::Expecting { since_ms };
    }
    if facts.goal_active {
        return ActivityState::Goal;
    }
    if facts.capacity_retry_armed {
        return ActivityState::Retry;
    }
    ActivityState::Idle {
        since_ms: facts.idle_since_ms,
    }
}

/// Whether anything the worker owns would be destroyed by killing it now.
///
/// This is the superset: on top of whatever the session is doing, it counts
/// the work that is accepted but not started (queued commands), the terminals
/// and shells the agent opened, a goal decision waiting to be applied, and
/// provider state that is not known to be settled. The durable execution flag
/// alone is not enough — a stale projection can report `Idle` while a turn the
/// harness started, or a tool it is still running, is live — which is why this
/// reads the classified state rather than that flag.
#[must_use]
pub fn has_work_in_flight(facts: &ActivityFacts) -> bool {
    quiet_at(facts, crate::clock::epoch_millis()).work_in_flight()
}

/// [`has_work_in_flight`] at a given time, for callers and tests that hold a clock.
#[must_use]
pub fn has_work_in_flight_at(facts: &ActivityFacts, now_ms: i64) -> bool {
    quiet_at(facts, now_ms).work_in_flight()
}

/// Whether the worker may be stopped without losing anything, or why not.
///
/// The three layers, in order: facts about turns that no judgment may
/// override; Jev's judgment about leftover processes, which can only make a
/// session quieter; and the process-fact rule that applies when Jev has said
/// nothing. See `.agents/docs/jev.md`, "Quiet".
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Quiet {
    Yes,
    /// Nothing is running, but a checkpoint barrier is held; stopping the
    /// worker would lose nothing, replacing it must still wait.
    Barrier,
    No(&'static str),
}

impl Quiet {
    #[must_use]
    pub fn is_yes(self) -> bool {
        self == Self::Yes
    }

    #[must_use]
    pub fn work_in_flight(self) -> bool {
        matches!(self, Self::No(_))
    }

    /// The reason, for a log line.
    #[must_use]
    pub fn reason(self) -> &'static str {
        match self {
            Self::Yes => "quiet",
            Self::Barrier => "checkpoint barrier held",
            Self::No(reason) => reason,
        }
    }
}

#[must_use]
pub fn quiet_at(facts: &ActivityFacts, now_ms: i64) -> Quiet {
    if facts.execution == RelayExecutionState::Closed {
        return Quiet::Yes;
    }
    // Layer 1: observed turn facts. Jev never overrides these.
    let state = classify(facts);
    if matches!(state, ActivityState::Turn { .. }) {
        return Quiet::No("turn in flight");
    }
    if matches!(state, ActivityState::Tool { .. }) {
        return Quiet::No("tool call in flight");
    }
    if turn_imminent(facts, now_ms) {
        return Quiet::No("background task settled; its notification turn is about to start");
    }
    if facts.execution != RelayExecutionState::Idle {
        return Quiet::No("execution flag is not idle");
    }
    if facts.queued_commands > 0 {
        return Quiet::No("queued command");
    }
    if facts.goal_running || facts.goal_pending_resume || facts.goal_decision {
        return Quiet::No("goal owns the session");
    }
    if facts.acp_ready == Some(false) {
        return Quiet::No("harness session still opening");
    }
    if facts.background_work_known == Some(false) {
        return Quiet::No("provider background state unknown");
    }
    if facts.capacity_retry_armed || matches!(state, ActivityState::Retry) {
        return Quiet::No("provider retry armed");
    }
    if facts.active_user_shells > 0 {
        return Quiet::No("user shell open");
    }
    // Only the provider can settle work it owns. For leftover processes we
    // also take Jev's judgment into account.
    if matches!(state, ActivityState::Background { .. })
        || (facts.background_needed != Some(false)
            && (facts.background_commands > 0 || facts.active_agent_terminals > 0))
    {
        return Quiet::No("background work");
    }
    if state.has_work_in_flight() {
        return Quiet::No("session state is not idle");
    }
    if facts.checkpoint_barrier {
        return Quiet::Barrier;
    }
    Quiet::Yes
}

/// Whether a prompt could start now: no turn, tool, queued command, user
/// shell, checkpoint barrier or goal question in the way.
///
/// Background commands and agents do not block it; whether they will move
/// the session on is [`driver_present`]'s question.
#[must_use]
pub fn can_submit(facts: &ActivityFacts) -> bool {
    submit_blockers(facts).is_empty()
}

/// What keeps [`can_submit`] false, one name per fact that is set, so a
/// caller that declines to submit can say why. Empty exactly when a prompt
/// could start.
#[must_use]
pub fn submit_blockers(facts: &ActivityFacts) -> Vec<&'static str> {
    let checks = [
        (
            facts.execution != RelayExecutionState::Idle,
            "execution is not idle",
        ),
        (facts.prompt_started_at_ms.is_some(), "a prompt is running"),
        (
            facts.harness_turn_started_at_ms.is_some(),
            "a turn the harness started is open",
        ),
        (
            !facts.tools_in_flight.is_empty(),
            "a tool call is in flight",
        ),
        (facts.queued_commands != 0, "commands are queued"),
        (facts.active_user_shells != 0, "a user shell is running"),
        (facts.checkpoint_barrier, "a checkpoint barrier is held"),
        (
            facts.checkpoint_only,
            "the session is held for a checkpoint",
        ),
        (
            facts.acp_ready == Some(false),
            "the agent connection is not ready",
        ),
        (facts.goal_pending_resume, "a goal resume is pending"),
        (facts.goal_decision, "a goal decision is pending"),
    ];
    checks
        .into_iter()
        .filter_map(|(blocked, name)| blocked.then_some(name))
        .collect()
}

/// Whether something other than Mjolnir will move the session on: a turn, an
/// active goal, an armed retry, or background work that Jev has not judged
/// idle. A `sleep infinity` counts only until that judgment, unlike in
/// [`has_work_in_flight`], which asks whether killing the worker loses work.
#[must_use]
pub fn driver_present(facts: &ActivityFacts) -> bool {
    driver_present_at(facts, crate::clock::epoch_millis())
}

/// The driver predicate at a caller-supplied instant.
#[must_use]
pub fn driver_present_at(facts: &ActivityFacts, now_ms: i64) -> bool {
    let state = classify(facts);
    matches!(state, ActivityState::Goal)
        || state.has_work_in_flight()
        || turn_imminent(facts, now_ms)
}

/// Whether nothing at all is happening, including no checkpoint barrier.
///
/// A held barrier is the one reason this refuses that is not itself work: a
/// caller already holding a barrier asks [`has_work_in_flight`] to learn
/// whether anything *else* is running.
#[must_use]
pub fn is_quiet(facts: &ActivityFacts) -> bool {
    quiet_at(facts, crate::clock::epoch_millis()).is_yes()
}

/// Whether a controller may replace this worker without losing work.
///
/// Older workers can appear quiet even when they cannot report native work.
#[must_use]
pub fn safe_to_replace(facts: &ActivityFacts, harness: HarnessKind) -> bool {
    safe_to_replace_for(facts, harness, WorkerReplacement::Other)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WorkerReplacement {
    AutomaticUpgrade,
    /// An explicit replacement or another operation that needs idle admission.
    Other,
}

/// What an idle verdict is asked for: which harness, which replacement, and
/// what the caller already knows or tolerates. Every question of the form
/// "may this worker be replaced, or held for a barrier?" is one
/// [`idle_for`] call with one of these.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct IdleContext {
    pub harness: HarnessKind,
    pub replacement: WorkerReplacement,
    /// Commands queued behind the caller's barrier cannot start until it
    /// releases, so a caller that already holds the barrier may tolerate them.
    pub queued_prompts_tolerated: bool,
    /// The checkpoint barrier in the facts is the caller's own.
    pub barrier_is_ours: bool,
    /// Terminal startup failure: this process never runs a harness, so only
    /// independently running processes count. Set by the relay state, which
    /// owns the fact.
    pub preparation_failed: bool,
    /// Live monitors the worker owns. A monitor will wake the session.
    pub active_monitors: usize,
    /// Private reviewer work the worker has admitted.
    pub reviewer_admissions: usize,
}

impl IdleContext {
    /// The strictest question: queued commands and any barrier count.
    #[must_use]
    pub fn new(harness: HarnessKind, replacement: WorkerReplacement) -> Self {
        Self {
            harness,
            replacement,
            queued_prompts_tolerated: false,
            barrier_is_ours: false,
            preparation_failed: false,
            active_monitors: 0,
            reviewer_admissions: 0,
        }
    }

    /// The caller holds the barrier the facts report.
    #[must_use]
    pub fn holding_barrier(mut self) -> Self {
        self.barrier_is_ours = true;
        self
    }

    /// Commands queued behind the caller's barrier do not make the worker busy.
    #[must_use]
    pub fn tolerating_queued_prompts(mut self) -> Self {
        self.queued_prompts_tolerated = true;
        self
    }

    /// What the worker itself knows beyond the facts: live monitors and
    /// admitted reviewer work.
    #[must_use]
    pub fn with_worker_admissions(mut self, monitors: usize, reviewers: usize) -> Self {
        self.active_monitors = monitors;
        self.reviewer_admissions = reviewers;
        self
    }

    /// Whether monitors or reviewer work alone rule the worker out, for a
    /// caller that confirms a barrier it already holds without asking again
    /// whether the session is idle.
    #[must_use]
    pub fn worker_admissions_block(&self) -> bool {
        self.active_monitors > 0 || self.reviewer_admissions > 0
    }
}

/// One cause that keeps a worker from being idle, named for a log line or a
/// refusal.
pub type BusyReason = &'static str;

/// Whether a worker may be replaced or held for a barrier, and if not, every
/// reason. There is no second list: `Idle` is exactly "no reason".
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum IdleVerdict {
    Idle,
    Busy(Vec<BusyReason>),
}

impl IdleVerdict {
    #[must_use]
    pub fn is_idle(&self) -> bool {
        matches!(self, Self::Idle)
    }

    /// The reasons, empty when idle.
    #[must_use]
    pub fn reasons(&self) -> &[BusyReason] {
        match self {
            Self::Idle => &[],
            Self::Busy(reasons) => reasons,
        }
    }
}

/// The one idle verdict. `now_ms` is the caller's instant; nothing here reads
/// a clock, so every decision made at one instant agrees.
#[must_use]
pub fn idle_for(facts: &ActivityFacts, context: &IdleContext, now_ms: i64) -> IdleVerdict {
    let mut facts = std::borrow::Cow::Borrowed(facts);
    if context.queued_prompts_tolerated && facts.queued_commands != 0 {
        facts.to_mut().queued_commands = 0;
    }
    if context.barrier_is_ours && facts.checkpoint_barrier {
        facts.to_mut().checkpoint_barrier = false;
    }
    let facts = &*facts;
    let mut reasons: Vec<BusyReason> = Vec::new();
    if context.active_monitors > 0 {
        reasons.push("a monitor is live");
    }
    if context.reviewer_admissions > 0 {
        reasons.push("reviewer work is admitted");
    }
    if context.preparation_failed {
        // This process can never start its harness. Accepted commands stay in
        // the journal; independently running processes must still settle.
        let checks = [
            (facts.checkpoint_barrier, "a checkpoint barrier is held"),
            (facts.active_user_shells > 0, "a user shell is open"),
            (
                facts.active_agent_terminals > 0,
                "an agent terminal is open",
            ),
            (
                facts.background_commands > 0,
                "background commands are running",
            ),
            (
                !facts.tools_in_flight.is_empty(),
                "a tool call is in flight",
            ),
        ];
        reasons.extend(
            checks
                .into_iter()
                .filter_map(|(blocked, name)| blocked.then_some(name)),
        );
        return verdict(reasons);
    }
    match quiet_at(facts, now_ms) {
        Quiet::Yes => {}
        Quiet::Barrier => reasons.push("a checkpoint barrier is held"),
        Quiet::No(_) => {
            if facts.checkpoint_barrier {
                reasons.push("a checkpoint barrier is held");
            }
            let before = reasons.len();
            reasons.extend(submit_blockers(facts));
            if facts.background_commands > 0 {
                reasons.push("background commands are running");
            }
            if facts.active_agent_terminals > 0 {
                reasons.push("an agent terminal is open");
            }
            if facts.background_work_known == Some(false) {
                reasons.push("background work is not known to be settled");
            }
            if reasons.len() == before {
                reasons.push("work is in flight");
            }
        }
    }
    reasons.extend(replacement_provider_blocker(
        facts,
        context.harness,
        context.replacement,
    ));
    verdict(reasons)
}

/// The barrier an idle reservation submits under its command ID.
///
/// A controller that bootstrapped with `BeginCheckpoint` (its legacy-goal
/// path) repeats that exact command ID to confirm the reservation. The
/// confirmation must keep the shape the worker already accepted: the same ID
/// with a different body is a different command. A fresh reservation takes
/// the shape this protocol allows: only a controller that can carry an
/// uncertain steer may checkpoint over one.
#[must_use]
pub fn reservation_barrier(
    accepted: Option<&crate::relay::RelayCommand>,
    protocol_version: u32,
) -> crate::relay::RelayCommand {
    match accepted {
        Some(command @ crate::relay::RelayCommand::BeginCheckpoint { .. }) => command.clone(),
        _ => crate::relay::RelayCommand::BeginCheckpoint {
            reason: Some("idle worker replacement".into()),
            preserves_uncertain_steering: protocol_version
                >= crate::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL,
        },
    }
}

fn verdict(reasons: Vec<BusyReason>) -> IdleVerdict {
    if reasons.is_empty() {
        IdleVerdict::Idle
    } else {
        IdleVerdict::Busy(reasons)
    }
}

/// [`idle_for`] at the current time, for a caller that has no instant of its
/// own. Prefer passing the instant of the surrounding decision.
#[must_use]
pub fn safe_to_replace_for(
    facts: &ActivityFacts,
    harness: HarnessKind,
    replacement: WorkerReplacement,
) -> bool {
    idle_for(
        facts,
        &IdleContext::new(harness, replacement),
        crate::clock::epoch_millis(),
    )
    .is_idle()
}

/// A worker that predates Antigravity task tracking cannot synchronize its inventory.
#[must_use]
pub fn legacy_antigravity_worker(
    harness: HarnessKind,
    background_work_known: Option<bool>,
) -> bool {
    harness == HarnessKind::Antigravity && background_work_known.is_none()
}

fn replacement_provider_blocker(
    facts: &ActivityFacts,
    harness: HarnessKind,
    replacement: WorkerReplacement,
) -> Option<&'static str> {
    match harness {
        HarnessKind::Codex if !facts.goal_synchronized => Some(
            "the Codex adapter has not reported goal and execution state since the worker or adapter last restarted",
        ),
        HarnessKind::Kimi if facts.background_work_known != Some(true) => {
            Some("Kimi background-agent state is not synchronized")
        }
        _ if replacement == WorkerReplacement::AutomaticUpgrade
            && legacy_antigravity_worker(harness, facts.background_work_known) =>
        {
            Some(
                "this legacy Antigravity worker has no native task tracking and cannot upgrade automatically",
            )
        }
        HarnessKind::Antigravity if facts.background_work_known == Some(false) => {
            Some("Antigravity background-task state is not synchronized")
        }
        _ => None,
    }
}

/// Why a Move is being admitted. Checkpoint callers use this to select
/// noninterrupting quota recovery.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum MovePurpose {
    Manual,
    QuotaRetry,
}

/// Shared interruption decision for Move preparation and source-lease validation.
#[must_use]
pub fn safe_to_move(facts: &ActivityFacts, harness: HarnessKind, _purpose: MovePurpose) -> bool {
    safe_to_replace(facts, harness)
}

/// What keeps [`safe_to_replace`] false, one name per cause, so a caller that
/// declines to replace a worker can say why. Empty exactly when
/// [`safe_to_replace_for`] is true, because both are [`idle_for`].
#[must_use]
pub fn replacement_blockers(
    facts: &ActivityFacts,
    harness: HarnessKind,
    replacement: WorkerReplacement,
) -> Vec<&'static str> {
    idle_for(
        facts,
        &IdleContext::new(harness, replacement),
        crate::clock::epoch_millis(),
    )
    .reasons()
    .to_vec()
}

/// Why provider-owned work rules out a routine checkpoint cut, or `None`.
///
/// This asks only about provider-owned work, which is a different question
/// from whether a turn is running: a checkpoint that finds a turn running can
/// try again in a minute, but a checkpoint taken while a native goal or a
/// background agent owns the session captures a state that does not exist.
/// Unknown native state fails closed.
///
/// Whether a routine checkpoint may start is [`routine_checkpoint_wait`],
/// which includes this. This alone is for a checkpoint that already holds its
/// barrier: the barrier accepts and queues new work, so work in flight no
/// longer says anything about the cut, but provider-owned work still does.
#[must_use]
pub fn checkpoint_blocker(facts: &ActivityFacts, harness: HarnessKind) -> Option<&'static str> {
    if facts.checkpoint_only || facts.execution == RelayExecutionState::Closed {
        None
    } else if harness == HarnessKind::Codex && !facts.goal_synchronized {
        Some("Codex goal and execution state is not synchronized; checkpoint deferred")
    } else if facts.goal_running || facts.goal_pending_resume || facts.goal_decision {
        Some("goal work is pending or running; checkpoint deferred")
    } else if harness != HarnessKind::Kimi {
        None
    } else if facts.background_work_known.is_none() {
        Some(
            "Kimi worker has not reported background-agent synchronization support; checkpoint requires a worker reporting synchronized task state",
        )
    } else if facts.background_work_known == Some(false) {
        Some(
            "Kimi background-agent state is not synchronized; checkpoint requires a synchronized empty task list",
        )
    } else if facts.background_commands > 0 {
        Some(
            "Kimi background agents are still active; checkpoint requires their completion and a synchronized empty task list",
        )
    } else {
        None
    }
}

/// Why a routine checkpoint has to wait.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CheckpointWait {
    /// A steering request is still settling.
    SteeringSettling,
    /// Provider-owned work that a checkpoint cut would capture half done. The
    /// text is [`checkpoint_blocker`]'s reason.
    ProviderWork(&'static str),
    /// The session is working: a turn, a tool, a queued command, a background
    /// command, a shell or a terminal. See [`has_work_in_flight`].
    WorkInFlight,
}

/// Whether a routine checkpoint may start now, or why it has to wait.
///
/// A routine checkpoint is one that can run again later: a recovery copy, or a
/// checkpoint someone asked for while the session runs. Close is not one; it
/// may interrupt the work instead.
///
/// This is the one answer. The recovery coordinator asks it before it starts a
/// copy, and the checkpoint asks it again before and while it opens its
/// barrier, because the session can start working in between. When the two
/// asked different questions, the coordinator started copies that the barrier
/// then deferred, once a second for as long as the disagreement lasted.
#[must_use]
pub fn routine_checkpoint_wait(
    facts: &ActivityFacts,
    harness: HarnessKind,
) -> Option<CheckpointWait> {
    if facts.steering_settling {
        return Some(CheckpointWait::SteeringSettling);
    }
    if let Some(reason) = checkpoint_blocker(facts, harness) {
        return Some(CheckpointWait::ProviderWork(reason));
    }
    has_work_in_flight(facts).then_some(CheckpointWait::WorkInFlight)
}

/// The four-valued phase to report for a session the daemon can see.
///
/// The execution flag is the phase, with one correction: a live turn the flag
/// has not caught up with is still running. `ActivityState::chat_phase` is the
/// same question for a session nobody can see, where there is no flag to read.
#[must_use]
pub fn chat_phase(facts: &ActivityFacts) -> RelayExecutionState {
    match facts.execution {
        RelayExecutionState::Closing | RelayExecutionState::Closed => facts.execution,
        _ if matches!(
            classify(facts),
            ActivityState::Turn { .. } | ActivityState::Tool { .. }
        ) =>
        {
            RelayExecutionState::Running
        }
        execution => execution,
    }
}

/// What to report about a session nobody can currently see.
///
/// The daemon calls this while it has no live connection to a worker: after
/// its own restart, during a reattach, or while the target is unreachable.
/// The worker itself is unaffected by any of that, so the honest answer is the
/// last state the durable projection recorded, marked unknown — never `Idle`,
/// which is what a default value used to produce and what made automation
/// treat a running turn as finished.
#[must_use]
pub fn while_disconnected(
    durable: MaterializedExecutionState,
    since_ms: Option<i64>,
) -> ActivityState {
    let last_known = match durable {
        MaterializedExecutionState::Idle => ActivityState::Idle { since_ms: None },
        MaterializedExecutionState::Running { started_at_ms } => ActivityState::Turn {
            started_at_ms: Some(started_at_ms),
            // Nobody can see the worker, so there is no ACP clock to read. The
            // silence age is genuinely unknown, and reporting the projection's
            // own timestamp here would present a disconnection as harness
            // silence.
            last_activity_at_ms: None,
        },
        MaterializedExecutionState::Closing => ActivityState::Closing,
        MaterializedExecutionState::Closed => ActivityState::Closed,
    };
    // A worker that is gone is gone: saying "unknown" about a closed session
    // would block the recovery that is supposed to clean it up.
    if matches!(last_known, ActivityState::Closed) {
        return ActivityState::Closed;
    }
    ActivityState::Unknown {
        last_known: Box::new(last_known),
        since_ms,
    }
}

/// How long a turn may go without a sign of life before the worker fails it.
///
/// Two bounds, because silence means two different things. With nothing in
/// flight, silence is a bridge that stopped relaying and the turn is lost
/// after `silence`. With a tool call open, silence is normal — a twenty-minute
/// build produces no protocol traffic at all — so only the much longer
/// `tool_call` bound applies, and it exists solely to catch a bridge that died
/// leaving a tool card open.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StallPolicy {
    /// Silence with nothing in flight. `None` disables the watchdog.
    pub silence: Option<Duration>,
    /// How long one tool call may run. `None` means no bound.
    pub tool_call: Option<Duration>,
}

impl StallPolicy {
    /// The shortest and longest a watchdog waits between two checks.
    pub const CHECK_FLOOR: Duration = Duration::from_millis(50);
    pub const CHECK_CEILING: Duration = Duration::from_secs(1);

    /// Whether either bound can ever trip.
    #[must_use]
    pub fn enabled(&self) -> bool {
        self.silence.is_some() || self.tool_call.is_some()
    }

    /// How long to wait before asking again, given what is in flight now.
    ///
    /// Never zero, because a caller sleeps on this in a loop and a zero wait
    /// would spin. Never longer than [`Self::CHECK_CEILING`] either: what is
    /// in flight changes while the watchdog waits — a tool call opens or ends
    /// — and a watchdog that had slept until the bound it computed from the
    /// old facts would miss the change entirely. Waking once a second and
    /// asking again costs nothing and is the only way the answer stays true
    /// to what is happening.
    #[must_use]
    pub fn next_check(&self, facts: &ActivityFacts, now_ms: i64) -> Duration {
        let remaining = match facts.tools_in_flight.first() {
            Some(oldest) => self
                .tool_call
                .map(|bound| bound.saturating_sub(elapsed(oldest.started_at_ms, now_ms))),
            None => match (self.silence, facts.last_acp_activity_at_ms) {
                (Some(bound), Some(last)) => Some(bound.saturating_sub(elapsed(last, now_ms))),
                (Some(bound), None) => Some(bound),
                (None, _) => None,
            },
        };
        remaining
            .unwrap_or(Self::CHECK_CEILING)
            .clamp(Self::CHECK_FLOOR, Self::CHECK_CEILING)
    }
}

/// Whether a turn has stopped responding, and why.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StallVerdict {
    /// Still alive: something arrived recently, or a tool call is running
    /// within its bound.
    Live,
    /// Nothing arrived and nothing is in flight.
    Silent { silent_ms: u64 },
    /// One tool call outlived the bound on a single tool call.
    ToolCall {
        tool_call_id: String,
        running_ms: u64,
        silent_ms: u64,
    },
}

/// Whether a running turn has stopped responding.
///
/// The rule that fixes the long-tool-call failure is one line of it: when a
/// tool call is open, the silence bound does not apply at all. A harness
/// blocked in a twenty-minute `cargo nextest` run sends no protocol traffic
/// and used to be failed for it, even though Mjolnir could see the tool call
/// it was blocked in the whole time.
#[must_use]
pub fn stall_verdict(facts: &ActivityFacts, policy: StallPolicy, now_ms: i64) -> StallVerdict {
    let silence = facts
        .last_acp_activity_at_ms
        .map(|last| elapsed(last, now_ms));
    let silent_ms = silence.unwrap_or_default().as_millis() as u64;
    if let Some(oldest) = facts.tools_in_flight.first() {
        let running = elapsed(oldest.started_at_ms, now_ms);
        return match policy.tool_call {
            Some(bound) if running >= bound => StallVerdict::ToolCall {
                tool_call_id: oldest.tool_call_id.clone(),
                running_ms: running.as_millis() as u64,
                silent_ms,
            },
            _ => StallVerdict::Live,
        };
    }
    // No evidence of activity at all is not evidence of silence: a turn is
    // marked active when its prompt is sent, so an empty clock means this
    // session has not started one.
    match (policy.silence, silence) {
        (Some(bound), Some(silence)) if silence >= bound => StallVerdict::Silent { silent_ms },
        _ => StallVerdict::Live,
    }
}

fn elapsed(since_ms: i64, now_ms: i64) -> Duration {
    Duration::from_millis(now_ms.saturating_sub(since_ms).max(0) as u64)
}

#[cfg(test)]
mod tests;
