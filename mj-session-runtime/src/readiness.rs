//! Startup readiness probes for native sessions and starting workers.

use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::AtomicBool;
use std::time::Duration;

use anyhow::{Context, Result, bail};

use crate::session_manager::StandaloneSession;
use crate::targets::{
    self, CancellableProcessExecutor, CommandExecutor, CommandSpec, ProvisionStage,
    ProvisionStageGuard,
};
use crate::worker_client::RelayClient;
use mj_core::config::HarnessKind;
use mj_core::relay::{HarnessPreparation, RelayExecutionState, RelayOperationalState};

use mj_worker_staging::worker_binary::{WorkerProbe, probe_worker};

pub use mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT;

/// How long a worker that has said nothing at all is waited for. A worker that
/// is recording startup progress is waited for longer; see
/// [`WORKER_STARTUP_PROGRESS_GRACE`].
const WORKER_STARTUP_CONNECT_TIMEOUT: Duration = Duration::from_secs(30);

/// How long a worker may stay on one startup step before serving begins.
/// Recovering a large durable journal is one legitimately slow step.
const WORKER_STARTUP_PROGRESS_GRACE: Duration = Duration::from_secs(60);

/// The longest a worker may take to accept a connection however much progress
/// it reports. This is the same ceiling the ACP runtime wait uses, so the two
/// cannot disagree about when a startup has gone on too long.
const WORKER_STARTUP_CONNECT_CEILING: Duration = NATIVE_SESSION_STARTUP_TIMEOUT;

/// Delay after a failed connection attempt before the next one starts.
const WORKER_STARTUP_CONNECT_INTERVAL: Duration = Duration::from_millis(500);

/// Delay between the end of one worker progress probe and the start of the
/// next, independently of the connection attempts. An in-flight connection is
/// retained across probes, including slow SSH hops. This is also the pace at
/// which an accepting worker is given a new attempt beside attempts that stay
/// unanswered: at most one per completed probe.
const WORKER_STARTUP_PROBE_INTERVAL: Duration = Duration::from_secs(3);

/// How often a wait loop looks for cancellation while it is idle.
pub const CANCELLATION_POLL_INTERVAL: Duration = Duration::from_millis(25);

pub enum NativeSessionReadiness {
    Waiting,
    Started,
    Preparing { step: String, since_ms: i64 },
    PreparationFailed { step: String, error: String },
    Ready(String),
    Closed,
}

pub use mj_session_types::HarnessPreparationFailure;

// Public only because the wait functions are generic over it; every
// implementor is a concrete type in this workspace, so no caller needs an
// auto trait bound on the futures.
#[allow(async_fn_in_trait)]
pub trait NativeSessionProbe {
    fn protocol_version(&self) -> u32 {
        mj_core::relay::RELAY_PROTOCOL_VERSION
    }

    async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness>;

    async fn readiness_observation(
        &mut self,
    ) -> Result<(NativeSessionReadiness, Option<(u64, String)>)> {
        Ok((self.native_session_readiness().await?, None))
    }

    /// Returns false when a queue-only wake requires polling for this wait.
    async fn wait_readiness_change(
        &mut self,
        _observed: (u64, String),
        _interrupted: impl std::future::Future<Output = ()>,
    ) -> Result<bool> {
        Ok(false)
    }
}

impl NativeSessionProbe for StandaloneSession {
    fn protocol_version(&self) -> u32 {
        StandaloneSession::protocol_version(self)
    }

    async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
        Ok(native_session_readiness(&self.sync().await?.operational))
    }
    async fn readiness_observation(
        &mut self,
    ) -> Result<(NativeSessionReadiness, Option<(u64, String)>)> {
        let snapshot = self.sync().await?;
        let observed = self
            .client
            .known_state_digest()
            .filter(|_| self.protocol_version() >= mj_core::relay::RELAY_CHANGE_WAIT_PROTOCOL)
            .map(|digest| (snapshot.operational.latest_ordinal, digest.to_owned()));
        Ok((native_session_readiness(&snapshot.operational), observed))
    }

    async fn wait_readiness_change(
        &mut self,
        observed: (u64, String),
        interrupted: impl std::future::Future<Output = ()>,
    ) -> Result<bool> {
        self.client
            .wait_readiness_change(observed, interrupted)
            .await
    }
}

impl NativeSessionProbe for RelayClient {
    fn protocol_version(&self) -> u32 {
        RelayClient::protocol_version(self)
    }

    async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
        Ok(native_session_readiness(&self.status().await?))
    }
    async fn readiness_observation(
        &mut self,
    ) -> Result<(NativeSessionReadiness, Option<(u64, String)>)> {
        let state = match self.call(mj_core::relay::RelayRequest::Status).await? {
            mj_core::relay::RelayResponsePayload::Status(state) => state,
            _ => bail!("unexpected readiness status response"),
        };
        let observed = mj_core::relay::RelayRequest::WaitForChange {
            after_ordinal: 0,
            state_digest: None,
        }
        .supported_at(self.protocol_version())
        .then(|| {
            mj_core::relay::relay_state_digest(&state).map(|digest| (state.latest_ordinal, digest))
        })
        .transpose()?;
        Ok((native_session_readiness(&state), observed))
    }

    async fn wait_readiness_change(
        &mut self,
        (after_ordinal, digest): (u64, String),
        interrupted: impl std::future::Future<Output = ()>,
    ) -> Result<bool> {
        let change = self
            .call_until(interrupted, async |client| {
                client
                    .wait_for_change(after_ordinal, Some(digest.clone()))
                    .await
            })
            .await?;
        // Readiness never drains these queues. A queue-only wake would repeat
        // immediately forever on this connection; fall back to polling once.
        Ok(!change.is_some_and(|change| {
            (change.subagent_queue_changed || change.guardian_queue_changed)
                && change.latest_ordinal == after_ordinal
                && change.state_digest == digest
        }))
    }
}

fn native_session_readiness(operational: &RelayOperationalState) -> NativeSessionReadiness {
    // A worker failure explains a closed relay more precisely.
    match operational.harness_preparation.clone() {
        Some(HarnessPreparation::Failed { step, error, .. }) => {
            NativeSessionReadiness::PreparationFailed { step, error }
        }
        _ if operational.execution == RelayExecutionState::Closed => NativeSessionReadiness::Closed,
        Some(HarnessPreparation::Preparing { step, since_ms }) => {
            NativeSessionReadiness::Preparing { step, since_ms }
        }
        _ if operational.native_session_is_ready() => NativeSessionReadiness::Ready(
            operational
                .native_session_id
                .clone()
                .expect("ready native session"),
        ),
        Some(HarnessPreparation::Started) => NativeSessionReadiness::Started,
        None => NativeSessionReadiness::Waiting,
    }
}

pub async fn wait_for_native_session(
    relay: &mut impl NativeSessionProbe,
    executor: &impl CommandExecutor,
    harness: HarnessKind,
) -> Result<String> {
    wait_for_native_session_with_stage(
        relay,
        executor,
        harness,
        ProvisionStage::Installing(harness),
    )
    .await
}

enum LegacyStartupDeadline {
    Unobserved,
    Legacy(tokio::time::Instant),
    Preparing,
    Started(tokio::time::Instant),
}

impl LegacyStartupDeadline {
    fn deadline(&self) -> Option<tokio::time::Instant> {
        match self {
            Self::Legacy(deadline) | Self::Started(deadline) => Some(*deadline),
            Self::Unobserved | Self::Preparing => None,
        }
    }

    fn observe(&mut self, readiness: &NativeSessionReadiness, now: tokio::time::Instant) {
        match readiness {
            NativeSessionReadiness::Preparing { .. } => *self = Self::Preparing,
            NativeSessionReadiness::Started => {
                if !matches!(self, Self::Started(_)) {
                    *self = Self::Started(now + NATIVE_SESSION_STARTUP_TIMEOUT);
                }
            }
            NativeSessionReadiness::Waiting
                if matches!(self, Self::Unobserved | Self::Preparing) =>
            {
                *self = Self::Legacy(now + NATIVE_SESSION_STARTUP_TIMEOUT);
            }
            NativeSessionReadiness::Waiting
            | NativeSessionReadiness::Ready(_)
            | NativeSessionReadiness::PreparationFailed { .. }
            | NativeSessionReadiness::Closed => {}
        }
    }
}

struct NativeReadinessStage<'a, E: CommandExecutor> {
    executor: &'a E,
    harness: HarnessKind,
    fallback: ProvisionStage,
    active: Option<(ProvisionStage, ProvisionStageGuard<'a, E>)>,
}

impl<'a, E: CommandExecutor> NativeReadinessStage<'a, E> {
    fn new(executor: &'a E, harness: HarnessKind, fallback: ProvisionStage) -> Self {
        let mut stage = Self {
            executor,
            harness,
            fallback,
            active: None,
        };
        stage.set(stage.fallback.clone());
        stage
    }

    fn observe(&mut self, readiness: &NativeSessionReadiness) {
        let stage = match readiness {
            NativeSessionReadiness::Preparing { step, since_ms } => {
                ProvisionStage::PreparingHarness {
                    harness: self.harness,
                    step: step.clone(),
                    since_ms: *since_ms,
                }
            }
            NativeSessionReadiness::Waiting | NativeSessionReadiness::Started => {
                self.fallback.clone()
            }
            NativeSessionReadiness::Ready(_)
            | NativeSessionReadiness::PreparationFailed { .. }
            | NativeSessionReadiness::Closed => {
                self.active.take();
                return;
            }
        };
        self.set(stage);
    }

    fn set(&mut self, stage: ProvisionStage) {
        if self
            .active
            .as_ref()
            .is_some_and(|(active, _)| *active == stage)
        {
            return;
        }
        self.active.take();
        self.active = Some((
            stage.clone(),
            ProvisionStageGuard::new(self.executor, stage),
        ));
    }
}

async fn wait_for_native_session_with_stage(
    relay: &mut impl NativeSessionProbe,
    executor: &impl CommandExecutor,
    harness: HarnessKind,
    fallback_stage: ProvisionStage,
) -> Result<String> {
    wait_for_startup(relay, executor, harness, fallback_stage, false)
        .await
        .map(|native_session_id| native_session_id.expect("waited for the native session"))
}

/// Wait until the worker has finished preparing its harness, with the same
/// stage display, failure reporting and cancellation as the full wait.
///
/// Worker services that preparation builds, such as the sub-agent queue,
/// refuse requests until then. A caller that must change one of them before
/// the harness can start a prompt waits here first, then waits for the native
/// session. A worker that predates preparation reporting serves only after
/// preparing, so its first answer already counts.
pub async fn wait_for_harness_prepared_in_stage(
    relay: &mut impl NativeSessionProbe,
    executor: &impl CommandExecutor,
    stage: ProvisionStage,
    harness: HarnessKind,
) -> Result<()> {
    wait_for_startup(relay, executor, harness, stage, true)
        .await
        .map(drop)
}

/// The shared startup wait. `None` means preparation finished and the caller
/// asked to stop there; otherwise the native session id.
async fn wait_for_startup(
    relay: &mut impl NativeSessionProbe,
    executor: &impl CommandExecutor,
    harness: HarnessKind,
    fallback_stage: ProvisionStage,
    until_prepared: bool,
) -> Result<Option<String>> {
    // Existing stalled workers cannot pass idle replacement admission. Keep
    // their old clock until upgraded; current workers are the sole decider.
    let mut deadline = (relay.protocol_version()
        < mj_core::relay::RELAY_WORKER_STARTUP_DEADLINE_PROTOCOL)
        .then_some(LegacyStartupDeadline::Unobserved);
    let mut stage = NativeReadinessStage::new(executor, harness, fallback_stage);
    let mut poll_delay = Duration::from_millis(100);
    let mut change_wait_usable = true;
    loop {
        if executor.cancellation_requested() {
            bail!("operation cancelled while waiting for ACP runtime startup");
        }
        let (readiness, observed) = {
            let readiness = relay.readiness_observation();
            tokio::pin!(readiness);
            loop {
                let now = tokio::time::Instant::now();
                if deadline
                    .as_ref()
                    .and_then(LegacyStartupDeadline::deadline)
                    .is_some_and(|end| now >= end)
                {
                    bail!(
                        "ACP runtime did not report session startup within {}s",
                        NATIVE_SESSION_STARTUP_TIMEOUT.as_secs()
                    );
                }
                let cancellation_poll = deadline
                    .as_ref()
                    .and_then(LegacyStartupDeadline::deadline)
                    .map_or(now + CANCELLATION_POLL_INTERVAL, |end| {
                        std::cmp::min(end, now + CANCELLATION_POLL_INTERVAL)
                    });
                tokio::select! {
                    readiness = &mut readiness => break readiness?,
                    _ = tokio::time::sleep_until(cancellation_poll) => {
                        if executor.cancellation_requested() {
                            bail!("operation cancelled while waiting for ACP runtime startup");
                        }
                    }
                }
            }
        };
        if executor.cancellation_requested() {
            bail!("operation cancelled while waiting for ACP runtime startup");
        }
        if let Some(deadline) = &mut deadline {
            deadline.observe(&readiness, tokio::time::Instant::now());
        }
        stage.observe(&readiness);
        match readiness {
            NativeSessionReadiness::Ready(native_session_id) => {
                return Ok(Some(native_session_id));
            }
            NativeSessionReadiness::Started | NativeSessionReadiness::Waiting if until_prepared => {
                return Ok(None);
            }
            NativeSessionReadiness::PreparationFailed { step, error } => {
                return Err(anyhow::Error::new(HarnessPreparationFailure {
                    step,
                    error,
                }));
            }
            NativeSessionReadiness::Closed => {
                bail!("ACP runtime stopped before starting its session")
            }
            NativeSessionReadiness::Waiting
            | NativeSessionReadiness::Started
            | NativeSessionReadiness::Preparing { .. } => {}
        }
        if executor.cancellation_requested() {
            bail!("operation cancelled while waiting for ACP runtime startup");
        }
        let now = tokio::time::Instant::now();
        if deadline
            .as_ref()
            .and_then(LegacyStartupDeadline::deadline)
            .is_some_and(|end| now >= end)
        {
            bail!(
                "ACP runtime did not report session startup within {}s",
                NATIVE_SESSION_STARTUP_TIMEOUT.as_secs()
            );
        }
        if change_wait_usable && let Some(observed) = observed {
            let end = deadline.as_ref().and_then(LegacyStartupDeadline::deadline);
            let can_keep_change_wait = relay
                .wait_readiness_change(observed, async {
                    loop {
                        if executor.cancellation_requested()
                            || end.is_some_and(|end| tokio::time::Instant::now() >= end)
                        {
                            break;
                        }
                        let now = tokio::time::Instant::now();
                        tokio::time::sleep_until(
                            end.map_or(now + CANCELLATION_POLL_INTERVAL, |end| {
                                std::cmp::min(end, now + CANCELLATION_POLL_INTERVAL)
                            }),
                        )
                        .await;
                    }
                })
                .await?;
            if can_keep_change_wait {
                poll_delay = Duration::from_millis(100);
                continue;
            }
            change_wait_usable = false;
        }
        let now = tokio::time::Instant::now();
        let next_poll = deadline
            .as_ref()
            .and_then(LegacyStartupDeadline::deadline)
            .map_or(now + poll_delay, |end| std::cmp::min(end, now + poll_delay));
        poll_delay = (poll_delay * 2).min(Duration::from_millis(500));
        loop {
            let now = tokio::time::Instant::now();
            if now >= next_poll {
                break;
            }
            tokio::time::sleep_until(std::cmp::min(next_poll, now + CANCELLATION_POLL_INTERVAL))
                .await;
            if executor.cancellation_requested() {
                bail!("operation cancelled while waiting for ACP runtime startup");
            }
        }
    }
}

/// Wait for the ACP-native session while exposing the part of launch that is
/// currently blocking. The guard is balanced on success, error, and cancel.
pub async fn wait_for_native_session_in_stage(
    relay: &mut impl NativeSessionProbe,
    executor: &impl CommandExecutor,
    stage: ProvisionStage,
    harness: HarnessKind,
) -> Result<String> {
    wait_for_native_session_with_stage(relay, executor, harness, stage).await
}

/// One connection attempt against a worker that was started moments ago, plus
/// a look at the worker itself so the retry loop can tell a worker that is
/// still starting from one that is never going to answer.
trait StartingWorkerProbe {
    type Relay: Send + 'static;

    fn connect(&self) -> impl std::future::Future<Output = Result<Self::Relay>> + Send + 'static;

    /// What the worker looks like on the target right now, or why the target
    /// could not tell.
    ///
    /// The wait never blocks on this: it runs the future beside the connection
    /// attempts and sets `cancelled` when it no longer needs the answer, so an
    /// implementation that waits on a target must stop once the flag is set.
    fn inspect(
        &self,
        cancelled: Arc<AtomicBool>,
    ) -> impl std::future::Future<Output = Result<WorkerProbe>> + Send + 'static;
}

struct StartingWorkerConnection<'a, Connect> {
    connect: Connect,
    spec: &'a CommandSpec,
    session_id: &'a str,
    locator: &'a targets::TargetLocator,
    worker_root: &'a str,
}

impl<Connect, Future, Relay> StartingWorkerProbe for StartingWorkerConnection<'_, Connect>
where
    Connect: Fn(CommandSpec, String) -> Future,
    Future: std::future::Future<Output = Result<Relay>> + Send + 'static,
    Relay: Send + 'static,
{
    type Relay = Relay;

    fn connect(&self) -> impl std::future::Future<Output = Result<Relay>> + Send + 'static {
        (self.connect)(self.spec.clone(), self.session_id.to_owned())
    }

    fn inspect(
        &self,
        cancelled: Arc<AtomicBool>,
    ) -> impl std::future::Future<Output = Result<WorkerProbe>> + Send + 'static {
        // The probe owns its executor: the caller's borrowed executor cannot
        // move to a blocking thread, and the wait must be able to cancel the
        // probe without cancelling the caller's operation. The probe command
        // carries its own node routing and no lifecycle stage, so only the
        // daemon's per-command log line is lost.
        let executor = CancellableProcessExecutor::new(cancelled);
        let locator = self.locator.clone();
        let worker_root = self.worker_root.to_owned();
        let session_id = self.session_id.to_owned();
        async move {
            mj_core::runtime::spawn_blocking(move || {
                probe_worker(&executor, &locator, &session_id, &worker_root)
            })
            .await
            .context("worker probe task failed")?
        }
    }
}

/// Connect to a worker daemon that was just started. The daemon binds its
/// control socket only after it recovers durable state, so the first attempts
/// usually fail; retry until the worker accepts, until the worker reports its
/// own death, or until the startup window closes.
pub async fn connect_started_worker(
    spec: &CommandSpec,
    session_id: &str,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Result<StandaloneSession> {
    connect_started_worker_with_timeout(
        spec,
        session_id,
        executor,
        locator,
        worker_root,
        WORKER_STARTUP_CONNECT_TIMEOUT,
    )
    .await
}

/// Connect for Create readiness without attaching a durable projection.
pub async fn connect_started_worker_status(
    spec: &CommandSpec,
    session_id: &str,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
) -> Result<RelayClient> {
    let mut connection = StartingWorkerConnection {
        connect: |spec: CommandSpec, session_id: String| async move {
            RelayClient::connect(&spec, &session_id).await
        },
        spec,
        session_id,
        locator,
        worker_root,
    };
    connect_to_starting_worker(&mut connection, executor, WORKER_STARTUP_CONNECT_TIMEOUT).await
}

/// Same as [`connect_started_worker`], with an explicit wait. Restarting a
/// worker over a large durable journal recovers that journal before it binds
/// `control.sock`, so a checkpoint bounce has to outlast that recovery.
pub async fn connect_started_worker_with_timeout(
    spec: &CommandSpec,
    session_id: &str,
    executor: &impl CommandExecutor,
    locator: &targets::TargetLocator,
    worker_root: &str,
    timeout: Duration,
) -> Result<StandaloneSession> {
    let mut connection = StartingWorkerConnection {
        connect: |spec: CommandSpec, session_id: String| async move {
            StandaloneSession::connect_command(&spec, &session_id).await
        },
        spec,
        session_id,
        locator,
        worker_root,
    };
    connect_to_starting_worker(&mut connection, executor, timeout).await
}

/// Marker on a failure from the startup connect wait, saying whether the
/// worker had got as far as publishing its control socket.
///
/// A worker that never did has no relay, no durable journal and no harness, so
/// starting a new one over the same root cannot duplicate or corrupt work. A
/// caller that wants to retry a failed start needs exactly this fact, and only
/// this wait knows it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct WorkerStartupFailure {
    pub reached_socket: bool,
}

impl std::fmt::Display for WorkerStartupFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.reached_socket {
            formatter.write_str("the worker had published its control socket")
        } else {
            formatter.write_str("the worker never published a control socket")
        }
    }
}

impl std::error::Error for WorkerStartupFailure {}

/// The worker refused checkout quiescence after opening an unsealed relay.
#[derive(Debug)]
pub struct UnsealedSuspendRefusal;

impl std::fmt::Display for UnsealedSuspendRefusal {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str("the worker refused to quiesce an unsealed suspend")
    }
}

impl std::error::Error for UnsealedSuspendRefusal {}

/// What one look at the worker says the wait should do next.
enum StartupVerdict {
    /// The worker will never answer. The string says why, and a refusal is the
    /// sentence the worker wrote for whoever asked.
    Hopeless(String, Option<String>),
    /// The worker is alive and on this step.
    Working(Option<String>),
}

fn verdict(probe: &WorkerProbe) -> StartupVerdict {
    // A worker that wrote its exit record, or whose process is gone, will never
    // accept a connection, so report what it did instead of waiting it out.
    if let Some(exit) = &probe.exit {
        return StartupVerdict::Hopeless(probe.to_string(), exit.refusal.clone());
    }
    // The worker clears the previous startup record after claiming its root;
    // a probe before then can still see the previous launch's records.
    // With no record and no process, the worker may not have started
    // yet: a detached launch returns before its shell reaches the worker's own
    // command line, which a loaded machine can take seconds to do. That is not
    // evidence of death, so only the clock ends this wait.
    if !probe.alive() && probe.startup.is_some() {
        return StartupVerdict::Hopeless(probe.to_string(), None);
    }
    StartupVerdict::Working(probe.step().map(ToOwned::to_owned))
}

/// Connection attempts in flight, each in its own task, with the instant each
/// started. Dropping the set aborts whatever is left.
struct ConnectAttempts<R> {
    tasks: tokio::task::JoinSet<(u64, Result<R>)>,
    started: HashMap<u64, tokio::time::Instant>,
    next_id: u64,
}

impl<R: Send + 'static> ConnectAttempts<R> {
    fn new() -> Self {
        Self {
            tasks: tokio::task::JoinSet::new(),
            started: HashMap::new(),
            next_id: 0,
        }
    }

    fn start(&mut self, attempt: impl std::future::Future<Output = Result<R>> + Send + 'static) {
        let id = self.next_id;
        self.next_id += 1;
        self.started.insert(id, tokio::time::Instant::now());
        self.tasks.spawn(async move { (id, attempt.await) });
    }

    fn is_empty(&self) -> bool {
        self.tasks.is_empty()
    }

    /// The outcome of one attempt that finished.
    fn settle(
        &mut self,
        joined: std::result::Result<(u64, Result<R>), tokio::task::JoinError>,
    ) -> Result<Result<R>> {
        let (id, result) = joined.context("worker relay connection task failed")?;
        self.started.remove(&id);
        Ok(result)
    }

    /// Whether every attempt still in flight began before `instant`.
    fn all_started_before(&self, instant: tokio::time::Instant) -> bool {
        self.started.values().all(|started| *started < instant)
    }
}

/// Wait for a worker that was just started to accept a relay connection.
///
/// The wait watches the worker, not only the clock. A worker that has died, or
/// that recorded its own exit, fails immediately with the reason. A worker that
/// keeps reaching new startup steps extends the initial window up to a ceiling.
/// Before serving, a stalled step fails after the progress grace. Once serving
/// is observed, only the ceiling ends the wait.
///
/// Nothing in the wait blocks. Connection attempts and progress probes each run
/// in their own tasks (at most one probe at a time), and the loop only selects
/// over them, its timers and cancellation. A probe still running when the wait
/// ends, for any reason, is cancelled, and the failure reports the last probe
/// that completed. A probe still running at the deadline is waited for, up to
/// the ceiling, because its result can extend the deadline. A connection that
/// finishes is used before any decision based on a probe.
///
/// A pending connection survives progress probes and is never cancelled for
/// being slow. A failed attempt is replaced after the connection interval. An
/// attempt can also sit unanswered in a previous worker's socket or backlog, so
/// an accepting worker gets a new attempt beside the pending ones whenever every
/// one of them began before the latest completed probe: that probe was an SSH
/// round trip made after they started, so the transport works and they are
/// presumed stuck. That is at most one new attempt per probe; the first attempt
/// to connect wins. The first probe follows the first failed attempt or the
/// probe interval.
async fn connect_to_starting_worker<P: StartingWorkerProbe>(
    probe: &mut P,
    executor: &impl CommandExecutor,
    timeout: Duration,
) -> Result<P::Relay> {
    let started = tokio::time::Instant::now();
    let ceiling = started + std::cmp::max(timeout, WORKER_STARTUP_CONNECT_CEILING);
    let mut deadline = started + timeout;
    let mut next_probe = started + WORKER_STARTUP_PROBE_INTERVAL;
    let mut step: Option<String> = None;
    let mut last_error: Option<anyhow::Error> = None;
    let mut stalled_on: Option<String> = None;
    // Why the latest probe of the worker failed, when it did.
    let mut probe_error: Option<anyhow::Error> = None;
    let mut accepting = false;
    let mut reached_socket = false;
    let mut attempts = ConnectAttempts::new();
    attempts.start(probe.connect());
    let mut next_attempt = started;
    let mut first_attempt = true;
    // The probe in flight, if any, and when it began. The guard cancels it, and
    // any later one, on every way out of this function.
    let probe_cancelled = Arc::new(AtomicBool::new(false));
    let _cancel_probes = CancellableProcessExecutor::new(probe_cancelled.clone()).cancel_on_drop();
    let mut probes: tokio::task::JoinSet<Result<WorkerProbe>> = tokio::task::JoinSet::new();
    let mut probe_began = started;
    // When the latest probe that told us about the worker began.
    let mut last_probe_began: Option<tokio::time::Instant> = None;
    // The deadline a final probe was started for, so each deadline gets one.
    let mut final_probe_for: Option<tokio::time::Instant> = None;
    // Results the select below took from a set, to settle in a fixed order.
    let mut woke_attempt = None;
    let mut woke_probe = None;
    loop {
        if executor.cancellation_requested() {
            bail!("operation cancelled while connecting to the worker relay");
        }
        // A connection that finished is used before any probe is read.
        while let Some(joined) = woke_attempt
            .take()
            .or_else(|| attempts.tasks.try_join_next())
        {
            match attempts.settle(joined)? {
                Ok(relay) => return Ok(relay),
                Err(error) => last_error = Some(error),
            }
            if first_attempt {
                next_probe = tokio::time::Instant::now();
                first_attempt = false;
            }
            next_attempt = tokio::time::Instant::now() + WORKER_STARTUP_CONNECT_INTERVAL;
        }
        if let Some(joined) = woke_probe.take().or_else(|| probes.try_join_next()) {
            let inspected = joined.context("worker probe task failed")?;
            let now = tokio::time::Instant::now();
            next_probe = now + WORKER_STARTUP_PROBE_INTERVAL;
            match inspected {
                Ok(found) => {
                    probe_error = None;
                    last_probe_began = Some(probe_began);
                    accepting |= found.accepting();
                    reached_socket |= found.reached_socket();
                    match verdict(&found) {
                        StartupVerdict::Hopeless(reason, refusal) => {
                            let error = last_error
                                .take()
                                .unwrap_or_else(|| {
                                    anyhow::anyhow!(
                                        "the connection attempt was still pending after {}s",
                                        started.elapsed().as_secs()
                                    )
                                })
                                .context(reason)
                                .context(WorkerStartupFailure { reached_socket });
                            return Err(match refusal {
                                Some(refusal) => {
                                    let error = error
                                        .context(mj_core::refusal::Refusal::precondition(refusal));
                                    if !reached_socket
                                        && found.step() == Some("checkout-quiescence")
                                    {
                                        error.context(UnsealedSuspendRefusal)
                                    } else {
                                        error
                                    }
                                }
                                None => error,
                            });
                        }
                        StartupVerdict::Working(reported) => {
                            // A worker alive on the login-environment step is a
                            // shell probe still running, not a stall: the probe
                            // owns that step's deadline and records its own exit
                            // if the deadline passes, so each look extends the
                            // wait (bounded by the ceiling) and stall detection
                            // keeps applying to the steps that follow it.
                            let probing_login_environment = matches!(
                                reported.as_deref(),
                                Some(step)
                                    if step == mj_core::relay::WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT
                            );
                            if accepting {
                                deadline = ceiling;
                                step = reported;
                                stalled_on = None;
                            } else if reported != step || probing_login_environment {
                                // The worker is getting somewhere. Let it, up to
                                // the ceiling: what it is doing takes as long as
                                // the session's own data takes.
                                step = reported;
                                deadline =
                                    std::cmp::min(ceiling, now + WORKER_STARTUP_PROGRESS_GRACE);
                                stalled_on = None;
                            } else if step.is_some() {
                                stalled_on = step.clone();
                            }
                        }
                    }
                }
                Err(error) => {
                    tracing::debug!(error = %format!("{error:#}"), "could not probe a starting worker");
                    probe_error = Some(error);
                }
            }
        }
        let now = tokio::time::Instant::now();
        // The decision at the deadline needs a current look at the worker: the
        // last probe may predate a step or the socket. With no probe running,
        // one final probe starts; it, or a probe still running, is waited for up
        // to the ceiling, and progress it reports extends the deadline.
        if now >= deadline
            && now < ceiling
            && probes.is_empty()
            && final_probe_for != Some(deadline)
        {
            final_probe_for = Some(deadline);
            probe_began = now;
            first_attempt = false;
            probes.spawn(probe.inspect(probe_cancelled.clone()));
        }
        if now >= deadline && (probes.is_empty() || now >= ceiling) {
            if !attempts.is_empty() {
                last_error = Some(anyhow::anyhow!(
                    "the connection attempt was still pending after {}s",
                    started.elapsed().as_secs()
                ));
            } else if let Some(error) = last_error.take() {
                last_error = Some(error.context("the last connection attempt failed"));
            }
            break;
        }
        if probes.is_empty() && now >= next_probe {
            probe_began = now;
            first_attempt = false;
            probes.spawn(probe.inspect(probe_cancelled.clone()));
        }
        // An attempt made before this worker accepted can sit in a previous
        // worker's socket or backlog and never be answered.
        let pending_are_stuck =
            accepting && last_probe_began.is_some_and(|probed| attempts.all_started_before(probed));
        if now >= next_attempt && (attempts.is_empty() || pending_are_stuck) {
            attempts.start(probe.connect());
        }
        let limit = if now >= deadline { ceiling } else { deadline };
        let mut wake = std::cmp::min(limit, now + CANCELLATION_POLL_INTERVAL);
        if probes.is_empty() {
            wake = std::cmp::min(wake, next_probe);
        }
        if next_attempt > now {
            wake = std::cmp::min(wake, next_attempt);
        }
        let attempts_pending = !attempts.is_empty();
        let probes_pending = !probes.is_empty();
        tokio::select! {
            biased;
            Some(joined) = attempts.tasks.join_next(), if attempts_pending => {
                woke_attempt = Some(joined);
            }
            Some(joined) = probes.join_next(), if probes_pending => {
                woke_probe = Some(joined);
            }
            _ = tokio::time::sleep_until(wake) => {}
        }
    }
    let waited = started.elapsed().as_secs();
    let gave_up = if accepting {
        format!(
            "the worker has been accepting connections since its \"serving\" step (last step {step:?})",
            step = step.as_deref().unwrap_or("serving")
        )
    } else {
        match stalled_on {
            Some(step) => format!(
                "the worker has been on the startup step {step:?} for {}s without progress",
                WORKER_STARTUP_PROGRESS_GRACE.as_secs()
            ),
            None => match &step {
                Some(step) => format!(
                    "worker relay did not accept a connection in {waited}s; \
                 its last startup step was {step:?}"
                ),
                None => match &probe_error {
                    Some(probe_error) => format!(
                        "worker relay did not accept a connection in {waited}s; \
                     the worker could not be probed: {probe_error:#}"
                    ),
                    None => format!(
                        "worker relay did not accept a connection in {waited}s; \
                     it recorded no startup step"
                    ),
                },
            },
        }
    };
    let marker = WorkerStartupFailure { reached_socket };
    match last_error {
        Some(error) => Err(error.context(gave_up).context(marker)),
        None => Err(anyhow::Error::new(marker).context(gave_up)),
    }
}

#[cfg(test)]
mod tests {
    use std::cell::RefCell;

    use anyhow::{Result, bail};

    use crate::targets::{CancellableProcessExecutor, CommandOutput};
    use mj_worker_staging::worker_binary::{
        WorkerExitRecord, WorkerStartupRecord, WorkerStartupStep,
    };

    use super::*;

    #[tokio::test]
    async fn native_session_preparation_stage_carries_worker_step_and_start_time() {
        struct PreparingThenReady(bool);

        impl NativeSessionProbe for PreparingThenReady {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                if self.0 {
                    Ok(NativeSessionReadiness::Ready("native-1".into()))
                } else {
                    self.0 = true;
                    Ok(NativeSessionReadiness::Preparing {
                        step: "bridge-start".into(),
                        since_ms: 123_456,
                    })
                }
            }
        }

        struct RecordingExecutor {
            transitions: RefCell<Vec<(ProvisionStage, bool)>>,
        }

        impl CommandExecutor for RecordingExecutor {
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                mj_core::targets::DeadlinePause::none()
            }

            fn cancellation_requested_without_deadline(&self) -> bool {
                self.cancellation_requested()
            }

            fn execute_without_deadline(
                &self,
                command: &mj_core::targets::CommandSpec,
            ) -> anyhow::Result<mj_core::targets::CommandOutput> {
                self.execute(command)
            }

            fn execute_with_stdin_without_deadline(
                &self,
                command: &mj_core::targets::CommandSpec,
                input: &mut (dyn std::io::Read + Send),
            ) -> anyhow::Result<mj_core::targets::CommandOutput> {
                self.execute_with_stdin(command, input)
            }

            fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
                panic!("readiness must not execute {}", command.program)
            }

            fn stage_started(&self, stage: ProvisionStage) {
                self.transitions.borrow_mut().push((stage, true));
            }

            fn stage_finished(&self, stage: ProvisionStage) {
                self.transitions.borrow_mut().push((stage, false));
            }
        }

        let executor = RecordingExecutor {
            transitions: RefCell::new(Vec::new()),
        };
        let native_session_id = wait_for_native_session_in_stage(
            &mut PreparingThenReady(false),
            &executor,
            ProvisionStage::Installing(HarnessKind::Codex),
            HarnessKind::Codex,
        )
        .await
        .unwrap();

        assert_eq!(native_session_id, "native-1");
        let transitions = executor.transitions.into_inner();
        let preparing = ProvisionStage::PreparingHarness {
            harness: HarnessKind::Codex,
            step: "bridge-start".into(),
            since_ms: 123_456,
        };
        assert!(transitions.contains(&(preparing.clone(), true)));
        assert!(transitions.contains(&(preparing.clone(), false)));
        assert_eq!(preparing.label(), "Preparing Codex: bridge-start");
        assert_eq!(preparing.started_at_epoch_seconds(), Some(123));
    }

    #[tokio::test]
    async fn native_session_preparation_failure_names_worker_step_and_message() {
        struct FailedProbe;

        impl NativeSessionProbe for FailedProbe {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                Ok(NativeSessionReadiness::PreparationFailed {
                    step: "install-codex".into(),
                    error: "npm exited with status 1".into(),
                })
            }
        }

        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let error = wait_for_native_session(&mut FailedProbe, &executor, HarnessKind::Codex)
            .await
            .unwrap_err();

        assert_eq!(
            error.to_string(),
            "harness preparation failed at install-codex: npm exited with status 1"
        );
        assert_eq!(
            error.downcast_ref::<HarnessPreparationFailure>(),
            Some(&HarnessPreparationFailure {
                step: "install-codex".into(),
                error: "npm exited with status 1".into(),
            })
        );
    }

    #[tokio::test(start_paused = true)]
    async fn native_session_wait_observes_worker_failure_without_its_own_deadline() {
        use std::sync::atomic::{AtomicBool, AtomicU8, Ordering};

        struct ControlledProbe {
            state: std::sync::Arc<AtomicU8>,
            saw_started: std::sync::Arc<AtomicBool>,
        }

        impl NativeSessionProbe for ControlledProbe {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                match self.state.load(Ordering::Acquire) {
                    0 => Ok(NativeSessionReadiness::Preparing {
                        step: "install-codex".into(),
                        since_ms: 1_000,
                    }),
                    1 => {
                        self.saw_started.store(true, Ordering::Release);
                        Ok(NativeSessionReadiness::Started)
                    }
                    _ => Ok(NativeSessionReadiness::PreparationFailed {
                        step: "session-open".into(),
                        error: "worker startup deadline expired".into(),
                    }),
                }
            }
        }

        let state = std::sync::Arc::new(AtomicU8::new(0));
        let saw_started = std::sync::Arc::new(AtomicBool::new(false));
        let cancelled = std::sync::Arc::new(AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let probe = ControlledProbe {
            state: state.clone(),
            saw_started: saw_started.clone(),
        };
        let wait = mj_core::runtime::spawn(async move {
            let mut probe = probe;
            wait_for_native_session(&mut probe, &executor, HarnessKind::Codex).await
        });

        for _ in 0..4 {
            tokio::task::yield_now().await;
        }
        tokio::time::advance(NATIVE_SESSION_STARTUP_TIMEOUT + Duration::from_secs(1)).await;
        tokio::task::yield_now().await;
        assert!(!wait.is_finished(), "preparation must suspend the timeout");

        state.store(1, Ordering::Release);
        tokio::time::advance(Duration::from_millis(500)).await;
        for _ in 0..10 {
            tokio::task::yield_now().await;
            if saw_started.load(Ordering::Acquire) {
                break;
            }
        }
        assert!(saw_started.load(Ordering::Acquire));
        tokio::time::advance(NATIVE_SESSION_STARTUP_TIMEOUT - Duration::from_secs(1)).await;
        tokio::task::yield_now().await;
        assert!(
            !wait.is_finished(),
            "Started must receive the full 300 seconds"
        );
        tokio::time::advance(Duration::from_secs(2)).await;
        tokio::task::yield_now().await;
        assert!(
            !wait.is_finished(),
            "only the worker may decide startup expired"
        );
        state.store(2, Ordering::Release);
        tokio::time::advance(Duration::from_millis(100)).await;
        let error = wait.await.unwrap().unwrap_err();
        assert!(error.downcast_ref::<HarnessPreparationFailure>().is_some());
    }

    // A Move reopened sub-agent admission while the worker was still at
    // "review-baseline" and failed; the prepared wait must hold until Started.
    #[tokio::test(start_paused = true)]
    async fn harness_prepared_wait_holds_while_preparing_and_returns_at_started() {
        use std::sync::atomic::{AtomicU8, Ordering};

        struct StepsProbe(std::sync::Arc<AtomicU8>);

        impl NativeSessionProbe for StepsProbe {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                Ok(match self.0.load(Ordering::Acquire) {
                    0 => NativeSessionReadiness::Preparing {
                        step: "review-baseline".into(),
                        since_ms: 1_000,
                    },
                    1 => NativeSessionReadiness::Started,
                    _ => NativeSessionReadiness::Ready("native-1".into()),
                })
            }
        }

        let state = std::sync::Arc::new(AtomicU8::new(0));
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut probe = StepsProbe(state.clone());
        let wait = mj_core::runtime::spawn(async move {
            wait_for_harness_prepared_in_stage(
                &mut probe,
                &executor,
                ProvisionStage::Starting,
                HarnessKind::Claude,
            )
            .await
        });
        tokio::time::advance(NATIVE_SESSION_STARTUP_TIMEOUT * 2).await;
        tokio::task::yield_now().await;
        assert!(!wait.is_finished(), "preparing must hold the wait");

        state.store(1, Ordering::Release);
        tokio::time::advance(Duration::from_millis(200)).await;
        wait.await.unwrap().unwrap();

        // A worker that predates preparation reporting is already prepared.
        struct Legacy;
        impl NativeSessionProbe for Legacy {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                Ok(NativeSessionReadiness::Waiting)
            }
        }
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        wait_for_harness_prepared_in_stage(
            &mut Legacy,
            &executor,
            ProvisionStage::Starting,
            HarnessKind::Claude,
        )
        .await
        .unwrap();

        // A preparation failure still surfaces as the typed failure.
        struct Failed;
        impl NativeSessionProbe for Failed {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                Ok(NativeSessionReadiness::PreparationFailed {
                    step: "review-baseline".into(),
                    error: "boom".into(),
                })
            }
        }
        let error = wait_for_harness_prepared_in_stage(
            &mut Failed,
            &executor,
            ProvisionStage::Starting,
            HarnessKind::Claude,
        )
        .await
        .unwrap_err();
        assert!(error.downcast_ref::<HarnessPreparationFailure>().is_some());
    }

    #[tokio::test(start_paused = true)]
    async fn legacy_native_session_wait_keeps_its_deadline_until_worker_upgrade() {
        struct LegacyWaitingProbe;

        impl NativeSessionProbe for LegacyWaitingProbe {
            fn protocol_version(&self) -> u32 {
                mj_core::relay::RELAY_WORKER_STARTUP_DEADLINE_PROTOCOL - 1
            }

            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                Ok(NativeSessionReadiness::Waiting)
            }
        }

        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let wait = mj_core::runtime::spawn(async move {
            wait_for_native_session(&mut LegacyWaitingProbe, &executor, HarnessKind::Codex).await
        });
        tokio::task::yield_now().await;
        tokio::time::advance(NATIVE_SESSION_STARTUP_TIMEOUT - Duration::from_secs(1)).await;
        tokio::task::yield_now().await;
        assert!(!wait.is_finished());
        tokio::time::advance(Duration::from_secs(2)).await;
        tokio::task::yield_now().await;
        assert!(
            wait.await
                .unwrap()
                .unwrap_err()
                .to_string()
                .contains("did not report session startup")
        );
    }

    #[tokio::test]
    async fn native_session_wait_stops_as_soon_as_cancellation_is_observed() {
        struct CancellingProbe {
            cancelled: std::sync::Arc<std::sync::atomic::AtomicBool>,
            polls: usize,
        }

        impl NativeSessionProbe for CancellingProbe {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                self.polls += 1;
                self.cancelled
                    .store(true, std::sync::atomic::Ordering::Release);
                Ok(NativeSessionReadiness::Waiting)
            }
        }

        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled.clone());
        let mut probe = CancellingProbe {
            cancelled,
            polls: 0,
        };

        let error = wait_for_native_session(&mut probe, &executor, HarnessKind::Codex)
            .await
            .unwrap_err();

        assert_eq!(probe.polls, 1);
        assert!(
            error
                .to_string()
                .contains("operation cancelled while waiting for ACP runtime startup")
        );
    }
    #[tokio::test]
    async fn native_session_wait_cancels_while_readiness_probe_is_pending() {
        struct PendingProbe {
            polls: usize,
        }

        impl NativeSessionProbe for PendingProbe {
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                self.polls += 1;
                std::future::pending().await
            }
        }

        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled.clone());
        let mut probe = PendingProbe { polls: 0 };
        let cancellation = mj_core::runtime::spawn(async move {
            tokio::time::sleep(std::time::Duration::from_millis(10)).await;
            cancelled.store(true, std::sync::atomic::Ordering::Release);
        });
        let started = tokio::time::Instant::now();

        let error = wait_for_native_session(&mut probe, &executor, HarnessKind::Codex)
            .await
            .unwrap_err();
        cancellation.await.unwrap();

        assert_eq!(probe.polls, 1);
        assert!(started.elapsed() < std::time::Duration::from_millis(250));
        assert!(
            error
                .to_string()
                .contains("operation cancelled while waiting for ACP runtime startup")
        );
    }
    /// Scripted stand-in for a worker that is still binding its control
    /// socket. It fails every connection until `accepts_after_attempts`,
    /// reports a recorded death once `death_after_attempts` attempts ran, and
    /// otherwise looks alive on the step `steps` names for that attempt.
    #[derive(Clone)]
    struct FakeStartingWorker {
        attempts: std::sync::Arc<std::sync::atomic::AtomicUsize>,
        accepts_after_attempts: Option<usize>,
        death_after_attempts: Option<usize>,
        vanishes_after_attempts: Option<usize>,
        /// Reports this same step every time: a worker that is not moving.
        stuck_step: Option<&'static str>,
        /// Reports a different step every attempt: a worker that is moving.
        progressing: bool,
        /// The sentence a refusing worker left in its exit record.
        refusal: Option<&'static str>,
        cancel_on_attempt: Option<std::sync::Arc<std::sync::atomic::AtomicBool>>,
        /// A connect that is not yet accepted never returns, like a hello to a
        /// socket nobody accepts on.
        hangs: bool,
        connect_delay: Duration,
        inspections: std::sync::Arc<std::sync::atomic::AtomicUsize>,
        /// Reports the step of the same number, counting from one, once that
        /// many attempts have run: a record that advances through its steps.
        steps: &'static [&'static str],
        /// Shows no process and no record until this many attempts have run:
        /// a detached launch whose worker has not started yet.
        not_started_until: Option<usize>,
        /// What the attempts do, by start order, before `hangs` and
        /// `accepts_after_attempts` decide the rest.
        script: &'static [AttemptOutcome],
        /// A probe that never returns until it is cancelled, like an `ssh`
        /// that keeps being refused before authentication.
        probe_hangs: bool,
        /// How long a probe takes to answer; what it sees is read when it starts.
        probe_delay: Duration,
        /// Set once a hanging probe saw its cancellation.
        probe_cancelled: std::sync::Arc<std::sync::atomic::AtomicBool>,
    }

    #[derive(Clone, Copy)]
    enum AttemptOutcome {
        Hang,
        Refuse,
        Accept,
    }

    impl FakeStartingWorker {
        fn never_accepts() -> Self {
            Self {
                attempts: std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0)),
                accepts_after_attempts: None,
                death_after_attempts: None,
                vanishes_after_attempts: None,
                stuck_step: None,
                progressing: false,
                refusal: None,
                cancel_on_attempt: None,
                hangs: false,
                connect_delay: Duration::ZERO,
                inspections: std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0)),
                steps: &[],
                not_started_until: None,
                script: &[],
                probe_hangs: false,
                probe_delay: Duration::ZERO,
                probe_cancelled: std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false)),
            }
        }

        fn accepting_after(attempts: usize) -> Self {
            Self {
                accepts_after_attempts: Some(attempts),
                ..Self::never_accepts()
            }
        }
    }
    impl StartingWorkerProbe for FakeStartingWorker {
        type Relay = &'static str;

        fn connect(
            &self,
        ) -> impl std::future::Future<Output = Result<&'static str>> + Send + 'static {
            let worker = self.clone();
            async move {
                tokio::time::sleep(worker.connect_delay).await;
                worker
                    .attempts
                    .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                if let Some(cancel) = &worker.cancel_on_attempt {
                    cancel.store(true, std::sync::atomic::Ordering::Release);
                }
                let attempt = worker.attempts.load(std::sync::atomic::Ordering::SeqCst);
                match worker.script.get(attempt - 1) {
                    Some(AttemptOutcome::Hang) => std::future::pending().await,
                    Some(AttemptOutcome::Refuse) => bail!("connect attempt {attempt} refused"),
                    Some(AttemptOutcome::Accept) => return Ok("relay"),
                    None => {}
                }
                match worker.accepts_after_attempts {
                    Some(accepts)
                        if worker.attempts.load(std::sync::atomic::Ordering::SeqCst) >= accepts =>
                    {
                        Ok("relay")
                    }
                    _ if worker.hangs => std::future::pending().await,
                    _ => bail!(
                        "connect attempt {} refused",
                        worker.attempts.load(std::sync::atomic::Ordering::SeqCst)
                    ),
                }
            }
        }

        fn inspect(
            &self,
            cancelled: std::sync::Arc<std::sync::atomic::AtomicBool>,
        ) -> impl std::future::Future<Output = Result<WorkerProbe>> + Send + 'static {
            let result = self.inspect_now();
            let hangs = self.probe_hangs;
            let delay = self.probe_delay;
            let observed = self.probe_cancelled.clone();
            async move {
                if !hangs {
                    tokio::time::sleep(delay).await;
                    return result;
                }
                // Like the real probe, this keeps running on its own thread
                // after the wait drops its handle, and stops only when told.
                mj_core::runtime::spawn(async move {
                    while !cancelled.load(std::sync::atomic::Ordering::Acquire) {
                        tokio::time::sleep(Duration::from_millis(10)).await;
                    }
                    observed.store(true, std::sync::atomic::Ordering::Release);
                    bail!("the worker probe was cancelled")
                })
                .await?
            }
        }
    }

    impl FakeStartingWorker {
        fn inspect_now(&self) -> Result<WorkerProbe> {
            self.inspections
                .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            if self.not_started_until.is_some_and(|started| {
                self.attempts.load(std::sync::atomic::Ordering::SeqCst) < started
            }) {
                return Ok(WorkerProbe {
                    startup: None,
                    exit: None,
                    pids: vec![],
                });
            }
            let exited = self.death_after_attempts.is_some_and(|died_after| {
                self.attempts.load(std::sync::atomic::Ordering::SeqCst) >= died_after
            });
            let gone = self.vanishes_after_attempts.is_some_and(|gone_after| {
                self.attempts.load(std::sync::atomic::Ordering::SeqCst) >= gone_after
            });
            // The history holds only the steps reached so far; a stuck worker
            // has reached all of them.
            let reached = if self.stuck_step.is_some() {
                self.steps
            } else {
                &self.steps[..self
                    .inspections
                    .load(std::sync::atomic::Ordering::SeqCst)
                    .max(1)
                    .min(self.steps.len())]
            };
            let step = if let Some(step) = self.stuck_step {
                Some(step.to_owned())
            } else if let Some(step) = reached.last() {
                Some((*step).to_owned())
            } else if self.progressing {
                Some(format!(
                    "step-{}",
                    self.inspections.load(std::sync::atomic::Ordering::SeqCst)
                ))
            } else {
                None
            };
            Ok(WorkerProbe {
                startup: step.map(|step| WorkerStartupRecord {
                    step,
                    steps: reached
                        .iter()
                        .map(|step| WorkerStartupStep {
                            step: (*step).to_owned(),
                        })
                        .collect(),
                }),
                exit: exited.then(|| WorkerExitRecord {
                    reason: "durable relay open failed".into(),
                    refusal: self.refusal.map(ToOwned::to_owned),
                    at: None,
                    harness_startup_failure: None,
                }),
                pids: if exited || gone { vec![] } else { vec![41] },
            })
        }
    }
    // Hard-won: b5e0edb9: startup gave up before a worker completed its delayed relay startup
    #[tokio::test(start_paused = true)]
    async fn startup_connect_retries_until_worker_accepts() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker::accepting_after(4);

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 4);
    }
    // Hard-won: b5e0edb9: startup waited through its timeout after the worker had recorded death
    #[tokio::test(start_paused = true)]
    async fn startup_connect_reports_a_worker_that_recorded_its_death() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            death_after_attempts: Some(1),
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 1);
        assert!(started.elapsed() < WORKER_STARTUP_CONNECT_INTERVAL);
        let reported = format!("{error:#}");
        assert!(
            reported.contains("the worker exited: durable relay open failed"),
            "{reported}"
        );
        assert!(reported.contains("connect attempt 1 refused"), "{reported}");
    }

    /// A worker that stopped on a precondition wrote a sentence for whoever
    /// asked. It has to reach the caller as a refusal, or a 409 with that
    /// sentence becomes a 500 with nothing.
    #[tokio::test(start_paused = true)]
    async fn startup_connect_carries_a_refusing_workers_own_sentence() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        const REFUSAL: &str = "the checkout still has an unknown holder";
        for (step, steps, refusal, expect_unsealed) in [
            ("checkout-quiescence", &[][..], Some(REFUSAL), true),
            (
                "checkout-quiescence",
                &["serving"][..],
                Some(REFUSAL),
                false,
            ),
            ("login-environment", &[][..], Some(REFUSAL), false),
            ("checkout-quiescence", &[][..], None, false),
        ] {
            let mut worker = FakeStartingWorker {
                death_after_attempts: Some(1),
                refusal,
                stuck_step: Some(step),
                steps,
                ..FakeStartingWorker::never_accepts()
            };
            let error =
                connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                    .await
                    .unwrap_err();
            assert_eq!(
                error.is::<UnsealedSuspendRefusal>(),
                expect_unsealed,
                "{error:#}"
            );
            assert_eq!(
                mj_core::refusal::Refusal::of(&error),
                refusal.map(mj_core::refusal::Refusal::precondition),
            );
        }
    }
    #[tokio::test(start_paused = true)]
    async fn startup_connect_stops_as_soon_as_cancellation_is_observed() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled.clone());
        let mut worker = FakeStartingWorker {
            cancel_on_attempt: Some(cancelled),
            ..FakeStartingWorker::never_accepts()
        };

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 1);
        assert!(
            error
                .to_string()
                .contains("operation cancelled while connecting to the worker relay"),
            "{error:#}"
        );
    }
    /// A worker whose startup steps keep changing is doing work proportional
    /// to the session's own data, so the wait must outlast its first window
    /// rather than reporting a healthy worker as a failure.
    // Hard-won: 9c9c8c9b: startup timed out a worker that continued making recorded progress
    #[tokio::test(start_paused = true)]
    async fn startup_connect_waits_past_the_first_window_for_a_worker_that_is_progressing() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        // 100 attempts at 500ms is 50 seconds, well past the 30-second window.
        let mut worker = FakeStartingWorker {
            progressing: true,
            ..FakeStartingWorker::accepting_after(100)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert!(
            started.elapsed() > WORKER_STARTUP_CONNECT_TIMEOUT,
            "the wait must have outlasted its first window, took {:?}",
            started.elapsed()
        );
    }

    /// A worker whose process is gone will never answer, so the wait ends at
    /// once and says which step it got to rather than timing out.
    // Hard-won: 9c9c8c9b: startup waited for a worker process that had already vanished
    #[tokio::test(start_paused = true)]
    async fn startup_connect_reports_a_worker_whose_process_vanished() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            vanishes_after_attempts: Some(1),
            stuck_step: Some(mj_core::relay::WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT),
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 1);
        assert!(started.elapsed() < WORKER_STARTUP_CONNECT_INTERVAL);
        let reported = format!("{error:#}");
        assert!(
            reported.contains("the worker process is gone"),
            "{reported}"
        );
        assert!(reported.contains("login-environment"), "{reported}");
    }

    /// A worker that is alive but has not moved for the grace period is stuck.
    /// Naming the step it is stuck on is the whole point of the record.
    // Hard-won: 9c9c8c9b: startup reported no progress instead of the live worker’s last recorded step
    #[tokio::test(start_paused = true)]
    async fn startup_connect_reports_the_step_a_live_worker_is_stuck_on() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            stuck_step: Some("review-baseline"),
            ..FakeStartingWorker::never_accepts()
        };

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        let reported = format!("{error:#}");
        assert!(
            reported.contains("review-baseline") && reported.contains("without progress"),
            "{reported}"
        );
    }

    /// A worker that stays on the login-environment step while its shell probe
    /// runs is not stalled: the probe owns that step's deadline, so the wait
    /// outlasts the per-step grace instead of reporting a healthy, slow
    /// startup as a failure.
    // Hard-won: #1452: a fixed 10s probe cap contradicted the startup ceiling,
    // and raising only the cap still died at the stall grace; the probe budget
    // and the startup wait must be one budget.
    #[tokio::test(start_paused = true)]
    async fn startup_connect_outlasts_a_slow_login_shell_probe() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        // 150 attempts at 500ms is 75 seconds: past the 60-second stall grace,
        // well inside the startup ceiling.
        let mut worker = FakeStartingWorker {
            stuck_step: Some(mj_core::relay::WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT),
            ..FakeStartingWorker::accepting_after(150)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert!(
            started.elapsed() > WORKER_STARTUP_PROGRESS_GRACE,
            "the wait must outlast the stall grace for a running probe, took {:?}",
            started.elapsed()
        );
    }

    /// The login probe's deadline and the startup wait's ceiling are one
    /// budget: the probe must always fit inside the ceiling, with slack for
    /// the launch itself, so a shell startup that overran reports the worker's
    /// own exit record instead of the wait giving up on a living worker.
    #[test]
    fn login_probe_deadline_fits_inside_the_worker_startup_ceiling() {
        assert!(
            mj_harness_install::login_environment::LOGIN_ENVIRONMENT_PROBE_TIMEOUT
                + Duration::from_secs(60)
                <= NATIVE_SESSION_STARTUP_TIMEOUT,
            "login probe budget {} plus 60s launch slack must fit the {} startup ceiling",
            mj_harness_install::login_environment::LOGIN_ENVIRONMENT_PROBE_TIMEOUT.as_secs(),
            NATIVE_SESSION_STARTUP_TIMEOUT.as_secs()
        );
    }

    #[tokio::test(start_paused = true)]
    async fn startup_connect_gives_up_with_the_last_error_after_the_deadline() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker::never_accepts();
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert!(
            worker.attempts.load(std::sync::atomic::Ordering::SeqCst) > 1,
            "{} attempts",
            worker.attempts.load(std::sync::atomic::Ordering::SeqCst)
        );
        assert!(started.elapsed() >= WORKER_STARTUP_CONNECT_TIMEOUT);
        let reported = format!("{error:#}");
        assert!(
            reported.contains(&format!(
                "connect attempt {} refused",
                worker.attempts.load(std::sync::atomic::Ordering::SeqCst)
            )),
            "{reported}"
        );
    }

    /// The failure behind #1192: the worker's socket accepts a connection into
    /// its backlog but nobody answers the hello, so the attempt never returns.
    /// The wait probes progress while retaining the attempt until it answers.
    // Hard-won: da519db5: one hanging relay attempt hid later worker progress and caused a false timeout
    #[tokio::test(start_paused = true)]
    async fn startup_connect_extends_past_a_hanging_attempt_while_the_record_advances() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        // One slow attempt spans repeated progress probes and the first window.
        let mut worker = FakeStartingWorker {
            connect_delay: Duration::from_secs(75),
            progressing: true,
            ..FakeStartingWorker::accepting_after(1)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert!(
            started.elapsed() > WORKER_STARTUP_CONNECT_TIMEOUT,
            "the wait must have outlasted its first window, took {:?}",
            started.elapsed()
        );
    }

    /// The #1192 hang itself: an attempt made before the worker accepted is
    /// never answered. Once the record shows "serving", a fresh attempt must
    /// connect instead of the wait sitting on the old one until the ceiling.
    // Hard-won: ee2e05027: an attempt hanging from before "serving" was kept until the ceiling
    #[tokio::test(start_paused = true)]
    async fn startup_connect_replaces_an_attempt_that_hangs_from_before_serving() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            hangs: true,
            steps: &[
                "start",
                "durable-relay",
                "bind-socket",
                "serving",
                "harness-resolve",
            ],
            ..FakeStartingWorker::accepting_after(2)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 2);
        assert!(
            started.elapsed() < WORKER_STARTUP_CONNECT_TIMEOUT,
            "took {:?}",
            started.elapsed()
        );
    }

    /// The attempt that hung from before "serving" is not the only one that can
    /// go unanswered: the extra attempt started at "serving" can fail, and a
    /// later one must still be allowed while the first is pending.
    // Hard-won: 2c66b7651: a hanging attempt blocked every later attempt once the extra attempt at "serving" had failed
    #[tokio::test(start_paused = true)]
    async fn startup_connect_retries_beside_a_hung_attempt_after_the_serving_attempt_fails() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            script: &[
                AttemptOutcome::Hang,
                AttemptOutcome::Refuse,
                AttemptOutcome::Accept,
            ],
            steps: &["start", "serving", "harness-resolve"],
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 3);
        assert!(
            started.elapsed() < WORKER_STARTUP_CONNECT_TIMEOUT,
            "took {:?}",
            started.elapsed()
        );
    }

    /// An attempt that hangs after "serving" was already observed is replaced
    /// one probe later, not at the ceiling, and a replacement that also hangs
    /// is replaced in turn.
    // Hard-won: 2c66b7651: an attempt hanging after "serving" was observed held the wait until the ceiling
    #[tokio::test(start_paused = true)]
    async fn startup_connect_replaces_attempts_that_hang_after_serving_was_observed() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            script: &[
                AttemptOutcome::Hang,
                AttemptOutcome::Hang,
                AttemptOutcome::Accept,
            ],
            steps: &["serving"],
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 3);
        assert!(
            started.elapsed()
                <= 2 * WORKER_STARTUP_PROBE_INTERVAL + WORKER_STARTUP_CONNECT_INTERVAL,
            "took {:?}",
            started.elapsed()
        );
    }

    /// A worker that is not yet accepting keeps its slow attempt alone: a
    /// completed probe is no evidence that the attempt is stuck.
    #[tokio::test(start_paused = true)]
    async fn startup_connect_adds_no_attempt_beside_a_pending_one_before_serving() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            connect_delay: Duration::from_secs(20),
            progressing: true,
            ..FakeStartingWorker::accepting_after(1)
        };

        assert_eq!(
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap(),
            "relay"
        );
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 1);
    }

    /// A probe against a target that keeps refusing never returns on its own.
    /// It must not hide a connection that finished, and it is cancelled when
    /// the wait ends.
    // Hard-won: 5cb64e019: a probe retrying SSH refusals blocked the wait from taking a finished connection
    #[tokio::test(start_paused = true)]
    async fn startup_connect_returns_a_relay_while_a_probe_never_returns() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            probe_hangs: true,
            connect_delay: Duration::from_secs(5),
            ..FakeStartingWorker::accepting_after(1)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert_eq!(started.elapsed(), Duration::from_secs(5));
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert!(
            worker
                .probe_cancelled
                .load(std::sync::atomic::Ordering::Acquire),
            "the probe was left running"
        );
    }

    /// With no connection to take, a probe that never returns holds the wait
    /// only until the ceiling, not forever, and is cancelled then.
    // Hard-won: 5cb64e019: a probe retrying SSH refusals blocked the wait past every deadline
    #[tokio::test(start_paused = true)]
    async fn startup_connect_fails_at_the_ceiling_while_a_probe_never_returns() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            probe_hangs: true,
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert_eq!(started.elapsed(), WORKER_STARTUP_CONNECT_CEILING);
        let reported = format!("{error:#}");
        assert!(reported.contains("connect attempt"), "{reported}");
        assert!(
            reported.contains("did not accept a connection"),
            "{reported}"
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert!(
            worker
                .probe_cancelled
                .load(std::sync::atomic::Ordering::Acquire),
            "the probe was left running"
        );
    }

    /// The first record appears in a probe that is still running when the
    /// first window closes. Its answer extends the wait, so the slow worker
    /// that was making progress is not reported as one that was not.
    #[tokio::test(start_paused = true)]
    async fn startup_connect_extends_on_progress_found_by_a_probe_running_at_the_deadline() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        // The first attempt fails at once, which starts the first probe. With
        // 10 s probes and a 3 s gap they begin at 0 s, 13 s and 26 s. The
        // attempts then fail every 0.5 s until the 81st at about 40 s. The
        // record appears with attempt 50, at about 24.5 s, so only the probe
        // that starts at 26 s sees it, and it answers at 36 s, after the 30 s
        // deadline.
        let mut worker = FakeStartingWorker {
            probe_delay: Duration::from_secs(10),
            not_started_until: Some(50),
            progressing: true,
            ..FakeStartingWorker::accepting_after(81)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert!(
            started.elapsed() > WORKER_STARTUP_CONNECT_TIMEOUT,
            "took {:?}",
            started.elapsed()
        );
    }

    /// The record appears after the last regular probe and before the
    /// deadline, with no probe running when the deadline comes. A final probe
    /// must see it, so the wait is extended instead of failing on stale state.
    // Hard-won: 681fc64d1: the wait failed at the deadline on the last sampled state, without looking again
    #[tokio::test(start_paused = true)]
    async fn startup_connect_takes_a_final_probe_at_the_deadline() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        // Attempts fail every 0.5 s and instant probes run every 3 s, the last
        // regular one at 27 s. The record appears with attempt 58, at about
        // 28.5 s; the worker accepts with attempt 90, at about 44.5 s.
        let mut worker = FakeStartingWorker {
            not_started_until: Some(58),
            progressing: true,
            ..FakeStartingWorker::accepting_after(90)
        };
        let started = tokio::time::Instant::now();

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
        assert!(
            started.elapsed() > WORKER_STARTUP_CONNECT_TIMEOUT,
            "took {:?}",
            started.elapsed()
        );
    }

    // Hard-won: ee2e05027: probing before connecting consumed the previous worker's death record
    #[tokio::test(start_paused = true)]
    async fn startup_connect_tries_connection_before_reading_old_death_record() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            death_after_attempts: Some(0),
            ..FakeStartingWorker::accepting_after(1)
        };
        assert_eq!(
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap(),
            "relay"
        );
        assert_eq!(
            worker.inspections.load(std::sync::atomic::Ordering::SeqCst),
            0
        );
    }

    // Hard-won: ee2e05027: a synchronous startup probe stopped polling an otherwise successful connection
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn startup_connect_completes_during_a_blocking_probe_past_the_deadline() {
        struct BlockingProbe;
        impl StartingWorkerProbe for BlockingProbe {
            type Relay = &'static str;

            // An `async fn` would borrow `self`; the trait needs a 'static future.
            #[allow(clippy::manual_async_fn)]
            fn connect(
                &self,
            ) -> impl std::future::Future<Output = Result<Self::Relay>> + Send + 'static
            {
                async {
                    tokio::time::sleep(Duration::from_secs(4)).await;
                    Ok("relay")
                }
            }

            // As for `connect`, the trait needs a 'static future.
            #[allow(clippy::manual_async_fn)]
            fn inspect(
                &self,
                _cancelled: std::sync::Arc<std::sync::atomic::AtomicBool>,
            ) -> impl std::future::Future<Output = Result<WorkerProbe>> + Send + 'static
            {
                // The first probe starts after 3 s. The connection completes at
                // 4 s while this probe blocks, and the deadline is 4.5 s.
                async {
                    mj_core::runtime::spawn_blocking(|| {
                        std::thread::sleep(Duration::from_secs(2));
                        Ok(WorkerProbe {
                            startup: None,
                            exit: None,
                            pids: vec![41],
                        })
                    })
                    .await?
                }
            }
        }
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        assert_eq!(
            connect_to_starting_worker(&mut BlockingProbe, &executor, Duration::from_millis(4500))
                .await
                .unwrap(),
            "relay"
        );
    }

    // Hard-won: da519db5: its per-attempt cut-off cancelled every connection slower than one probe interval
    #[tokio::test(start_paused = true)]
    async fn startup_connect_preserves_slow_attempt_after_serving() {
        let executor = CancellableProcessExecutor::new(std::sync::Arc::new(
            std::sync::atomic::AtomicBool::new(false),
        ));
        let mut worker = FakeStartingWorker {
            steps: &["start", "bind-socket", "serving", "acp-session-open"],
            stuck_step: Some("acp-session-open"),
            connect_delay: Duration::from_secs(70),
            ..FakeStartingWorker::accepting_after(1)
        };
        assert_eq!(
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap(),
            "relay"
        );
        assert_eq!(worker.attempts.load(std::sync::atomic::Ordering::SeqCst), 1);
    }

    /// A hang after serving waits to the ceiling and names the last step,
    /// preserving the fact that the worker had already started accepting.
    // Hard-won: da519db5: hanging relay attempts hid the last recorded startup step in the failure
    #[tokio::test(start_paused = true)]
    async fn startup_connect_names_the_last_recorded_step_when_an_attempt_hangs_without_progress() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            hangs: true,
            steps: &["start", "bind-socket", "serving", "harness-resolve"],
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert!(
            started.elapsed() == WORKER_STARTUP_CONNECT_CEILING,
            "an accepting worker must be waited for up to the ceiling"
        );
        let reported = format!("{error:#}");
        assert!(reported.contains("harness-resolve"), "{reported}");
        assert!(reported.contains("accepting connections"), "{reported}");
        assert!(!reported.contains("never published"), "{reported}");
        assert!(!reported.contains("no startup step"), "{reported}");
        assert!(reported.contains("still pending"), "{reported}");
    }

    /// A detached launch returns before the worker's own process exists. On a
    /// loaded machine the first probes can find no process and no record, which
    /// is a worker that has not started yet, not one that died.
    // Hard-won: 5578e1b4: startup treated a worker that had not begun reporting as immediately dead
    #[tokio::test(start_paused = true)]
    async fn startup_connect_waits_for_a_worker_that_has_not_started_yet() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            not_started_until: Some(4),
            progressing: true,
            ..FakeStartingWorker::accepting_after(6)
        };

        let relay =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap();

        assert_eq!(relay, "relay");
    }

    /// A worker that never shows up at all is still reported, at the deadline,
    /// as one that recorded nothing.
    #[tokio::test(start_paused = true)]
    async fn startup_connect_reports_a_worker_that_never_started_at_the_deadline() {
        let cancelled = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let executor = CancellableProcessExecutor::new(cancelled);
        let mut worker = FakeStartingWorker {
            not_started_until: Some(usize::MAX),
            ..FakeStartingWorker::never_accepts()
        };
        let started = tokio::time::Instant::now();

        let error =
            connect_to_starting_worker(&mut worker, &executor, WORKER_STARTUP_CONNECT_TIMEOUT)
                .await
                .unwrap_err();

        assert!(started.elapsed() >= WORKER_STARTUP_CONNECT_TIMEOUT);
        let reported = format!("{error:#}");
        assert!(
            reported.contains("it recorded no startup step"),
            "{reported}"
        );
    }
    #[tokio::test(start_paused = true)]
    async fn legacy_readiness_polling_backs_off_with_a_bounded_cancellation_poll() {
        struct Legacy {
            polls: Vec<tokio::time::Instant>,
        }
        impl NativeSessionProbe for Legacy {
            fn protocol_version(&self) -> u32 {
                57
            }
            async fn native_session_readiness(&mut self) -> Result<NativeSessionReadiness> {
                self.polls.push(tokio::time::Instant::now());
                Ok(if self.polls.len() == 5 {
                    NativeSessionReadiness::Ready("ready".into())
                } else {
                    NativeSessionReadiness::Waiting
                })
            }
        }
        let mut probe = Legacy { polls: Vec::new() };
        let executor = CancellableProcessExecutor::new(Arc::default());
        wait_for_native_session(&mut probe, &executor, HarnessKind::Codex)
            .await
            .unwrap();
        let delays: Vec<_> = probe
            .polls
            .windows(2)
            .map(|pair| pair[1].duration_since(pair[0]).as_millis())
            .collect();
        assert_eq!(delays, vec![100, 200, 400, 500]);
    }

    #[tokio::test(start_paused = true)]
    async fn readiness_change_wait_uses_exact_probe_digest_and_abandons_on_cancel() {
        use mj_core::relay::{
            RelayRequest, RelayRequestEnvelope, RelayResponseBody, RelayResponseEnvelope,
            RelayResponsePayload,
        };
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
        for cancel in [false, true] {
            let root = tempfile::tempdir().unwrap();
            let mut state = mj_worker::relay::DurableRelay::open(
                root.path(),
                crate::worker_client::test_fixtures::SESSION_ID,
                "test",
            )
            .unwrap()
            .operational_state();
            state.harness_preparation = Some(mj_core::relay::HarnessPreparation::Preparing {
                step: "prepare".into(),
                since_ms: 0,
            });
            let expected_digest = mj_core::relay::relay_state_digest(&state).unwrap();
            let (controller, worker) = tokio::io::duplex(65536);
            let mut client = crate::worker_client::test_fixtures::duplex_relay_client(
                controller,
                crate::worker_client::test_fixtures::SESSION_ID,
            );
            let cancelled = Arc::new(AtomicBool::new(false));
            let signal = cancelled.clone();
            let peer = mj_core::runtime::spawn(async move {
                let (reader, mut writer) = tokio::io::split(worker);
                let mut lines = BufReader::new(reader).lines();
                for i in 0..3 {
                    let request: RelayRequestEnvelope =
                        serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
                    let payload = if i == 1 {
                        match request.request {
                            RelayRequest::WaitForChange {
                                after_ordinal,
                                state_digest,
                            } => {
                                assert_eq!(after_ordinal, state.latest_ordinal);
                                assert_eq!(state_digest.as_deref(), Some(expected_digest.as_str()));
                            }
                            request => panic!("expected wait, got {request:?}"),
                        }
                        if cancel {
                            signal.store(true, std::sync::atomic::Ordering::Release);
                            std::future::pending::<()>().await;
                        }
                        RelayResponsePayload::ChangeObserved {
                            latest_ordinal: state.latest_ordinal,
                            state_digest: expected_digest.clone(),
                            subagent_queue_changed: false,
                            guardian_queue_changed: false,
                            git_refs_changed: false,
                        }
                    } else {
                        assert!(matches!(request.request, RelayRequest::Status));
                        let mut state = state.clone();
                        if i == 0 {
                            state.harness_preparation =
                                Some(mj_core::relay::HarnessPreparation::Preparing {
                                    step: "prepare".into(),
                                    since_ms: 0,
                                });
                        } else {
                            state.execution = RelayExecutionState::Closed;
                        }
                        // Digest must describe exactly the state sent in the first status.
                        RelayResponsePayload::Status(state)
                    };
                    let mut frame = serde_json::to_vec(&RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok { payload },
                    })
                    .unwrap();
                    frame.push(b'\n');
                    writer.write_all(&frame).await.unwrap();
                }
            });
            let executor = CancellableProcessExecutor::new(cancelled);
            let result = wait_for_native_session(&mut client, &executor, HarnessKind::Codex).await;
            assert!(result.is_err());
            if cancel {
                assert!(client.status().await.is_err());
                peer.abort();
                let _ = peer.await;
            } else {
                peer.await.unwrap();
            }
        }
    }
    #[tokio::test(start_paused = true)]
    async fn readiness_queue_only_wake_disables_change_wait_and_backs_off() {
        use mj_core::relay::{
            RelayRequest, RelayRequestEnvelope, RelayResponseBody, RelayResponseEnvelope,
            RelayResponsePayload,
        };
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
        let root = tempfile::tempdir().unwrap();
        let mut state = mj_worker::relay::DurableRelay::open(
            root.path(),
            crate::worker_client::test_fixtures::SESSION_ID,
            "test",
        )
        .unwrap()
        .operational_state();
        state.harness_preparation = Some(HarnessPreparation::Preparing {
            step: "prepare".into(),
            since_ms: 0,
        });
        let digest = mj_core::relay::relay_state_digest(&state).unwrap();
        let (controller, worker) = tokio::io::duplex(65536);
        let mut client = crate::worker_client::test_fixtures::duplex_relay_client(
            controller,
            crate::worker_client::test_fixtures::SESSION_ID,
        );
        let peer = mj_core::runtime::spawn(async move {
            let (reader, mut writer) = tokio::io::split(worker);
            let mut lines = BufReader::new(reader).lines();
            let mut polls = Vec::new();
            let mut waits = 0;
            while let Some(line) = lines.next_line().await.unwrap() {
                let request: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
                let payload = match request.request {
                    RelayRequest::Status => {
                        polls.push(tokio::time::Instant::now());
                        let mut state = state.clone();
                        if polls.len() == 5 {
                            state.execution = RelayExecutionState::Closed;
                            state.harness_preparation = None;
                        }
                        RelayResponsePayload::Status(state)
                    }
                    RelayRequest::WaitForChange {
                        after_ordinal,
                        state_digest,
                    } => {
                        waits += 1;
                        assert_eq!(after_ordinal, state.latest_ordinal);
                        assert_eq!(state_digest.as_deref(), Some(digest.as_str()));
                        RelayResponsePayload::ChangeObserved {
                            latest_ordinal: state.latest_ordinal,
                            state_digest: digest.clone(),
                            subagent_queue_changed: true,
                            guardian_queue_changed: false,
                            git_refs_changed: false,
                        }
                    }
                    request => panic!("unexpected request {request:?}"),
                };
                let mut frame = serde_json::to_vec(&RelayResponseEnvelope {
                    request_id: request.request_id,
                    protocol_version: request.protocol_version,
                    body: RelayResponseBody::Ok { payload },
                })
                .unwrap();
                frame.push(b'\n');
                writer.write_all(&frame).await.unwrap();
                if polls.len() == 5 {
                    break;
                }
            }
            assert_eq!(
                waits, 1,
                "readiness cannot drain the queue, so stop issuing waits"
            );
            let delays: Vec<_> = polls
                .windows(2)
                .map(|pair| pair[1].duration_since(pair[0]).as_millis())
                .collect();
            assert_eq!(delays, vec![100, 200, 400, 500]);
        });
        let executor = CancellableProcessExecutor::new(Arc::default());
        let error = wait_for_native_session(&mut client, &executor, HarnessKind::Codex)
            .await
            .unwrap_err();
        assert!(error.to_string().contains("stopped before starting"));
        peer.await.unwrap();
    }
}
