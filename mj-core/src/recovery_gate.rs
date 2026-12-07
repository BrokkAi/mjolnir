//! Per-session coordination between foreground operations and background recovery.
use crate::state::move_machine::{self, CloseKind};
use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, Weak};
use tokio::sync::{Notify, mpsc, watch};
use tokio_util::sync::CancellationToken;
/// Resolves once an admission's cancellation flag is set. Admitted work that
/// cannot be cancelled by being dropped polls this instead.
pub async fn wait_until_cancelled(flag: &AtomicBool) {
    while !flag.load(Ordering::Acquire) {
        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
    }
}

/// A per-session reservation held by a foreground lifecycle operation. The
/// gate cannot admit conflicting background work until this value is dropped.
pub struct RecoveryReservation {
    _admission: ForegroundAdmission,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LifecycleOrigin {
    Person,
    Automatic,
}

#[derive(Clone)]
pub struct ForegroundAdmission(Arc<ForegroundHolder>);

struct ForegroundHolder {
    label: &'static str,
    identity: Arc<()>,
    session_id: String,
    gate: Arc<RecoveryGate>,
}

impl Drop for ForegroundHolder {
    fn drop(&mut self) {
        self.gate.release(&self.session_id, &self.identity);
    }
}

/// What a background admission is for. Background operations exclude each
/// other and every connection lease, except worker-upgrade preparation, which
/// leaves the running worker alone; foreground lifecycle operations preempt
/// each background holder.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BackgroundWork {
    /// Stops and replaces the worker, so it shares the session with nothing.
    WorkerReplacement,
    /// Prepares a worker upgrade (managed harness, worker binary) without
    /// touching the running worker or its connection, so other background
    /// work runs beside it. The swap widens the same admission to
    /// `WorkerReplacement` with [`RecoveryAttempt::widen_for_swap`].
    WorkerPreparation,
    RelayRecovery,
    WorkerObservation,
    DelegationDelivery,
    QuotaScheduling,
}

impl BackgroundWork {
    /// The operation named in admission wait notices.
    pub fn label(self) -> &'static str {
        match self {
            Self::WorkerReplacement => "worker upgrade",
            Self::WorkerPreparation => "worker upgrade preparation",
            Self::RelayRecovery => "relay recovery",
            Self::WorkerObservation => "worker readiness observation",
            Self::DelegationDelivery => "delegation delivery",
            Self::QuotaScheduling => "quota scheduling",
        }
    }

    /// Whether an admission of this kind may take the relay or a worker
    /// permit. Upgrade preparation shares the session, so it may not.
    pub fn acts_on_worker(self) -> bool {
        self != Self::WorkerPreparation
    }

    /// Whether two kinds may hold one session at once. Only upgrade
    /// preparation shares it, and never with another upgrade.
    fn runs_beside(self, other: Self) -> bool {
        let upgrade = |work| matches!(work, Self::WorkerPreparation | Self::WorkerReplacement);
        (self == Self::WorkerPreparation && !upgrade(other))
            || (other == Self::WorkerPreparation && !upgrade(self))
    }
}

/// Admission for the background work that acts on a session's live worker.
///
/// It is shared rather than per-coordinator so that one place decides which
/// kinds of work may run together on a session, and a foreground lifecycle
/// operation preempts all of them.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Refusal {
    pub cause: RefusalCause,
    pub holders: Vec<&'static str>,
    /// A holder that starts or replaces this session's worker (a foreground
    /// lifecycle or a worker replacement) is among the holders, so that holder
    /// observes the worker's boot and reports its failure.
    pub worker_owned: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RefusalCause {
    Closed,
    DaemonDraining,
    SessionHeld,
}

impl Refusal {
    fn draining() -> Self {
        Self {
            cause: RefusalCause::DaemonDraining,
            holders: vec!["daemon handoff"],
            worker_owned: false,
        }
    }
}

pub struct RecoveryGate {
    state: Mutex<RecoveryGateState>,
    closed: Notify,
    /// Which sessions are busy, for waiters. Published from inside the gate so
    /// every holder updates it, whatever started the work.
    busy: watch::Sender<BTreeSet<String>>,
}

impl Default for RecoveryGate {
    fn default() -> Self {
        Self {
            state: Mutex::default(),
            closed: Notify::new(),
            busy: watch::channel(BTreeSet::new()).0,
        }
    }
}

#[derive(Default)]
struct RecoveryGateState {
    closed: bool,
    next_close_token: u64,
    close_holds: BTreeMap<String, Vec<(u64, CloseKind)>>,
    /// In-flight work per session, each holder with the cancel flag its
    /// executor watches, so a foreground lifecycle operation can preempt it
    /// instead of waiting. A session's entry is never empty.
    busy: BTreeMap<String, Vec<BackgroundHolder>>,
    reservations: BTreeMap<String, Vec<Reservation>>,
    leases: BTreeMap<String, &'static str>,
    memory_sync: BTreeMap<String, Weak<ProjectMemorySyncSlot>>,
}

/// One session's turn sync or checkpoint capture. A checkpoint cancels the
/// turn holding this slot and owns it until capture finishes.
#[derive(Default)]
pub struct ProjectMemorySyncSlot {
    state: Mutex<MemorySyncState>,
    changed: Notify,
}

#[derive(Default)]
struct MemorySyncState {
    active: Option<Option<CancellationToken>>,
    checkpoints_waiting: usize,
}

pub struct ProjectMemorySyncGuard(Arc<ProjectMemorySyncSlot>);

struct CheckpointWaiter(Arc<ProjectMemorySyncSlot>);

impl Drop for CheckpointWaiter {
    fn drop(&mut self) {
        let mut state = self
            .0
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.checkpoints_waiting -= 1;
        self.0.changed.notify_waiters();
    }
}

impl Drop for ProjectMemorySyncGuard {
    fn drop(&mut self) {
        let mut state = self
            .0
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.active = None;
        self.0.changed.notify_waiters();
    }
}

impl ProjectMemorySyncSlot {
    /// Claim the slot without cancelling or waiting for an existing sync.
    pub fn try_exclusive(self: &Arc<Self>) -> Option<ProjectMemorySyncGuard> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.active.is_some() || state.checkpoints_waiting != 0 {
            return None;
        }
        state.active = Some(None);
        Some(ProjectMemorySyncGuard(self.clone()))
    }

    pub async fn wait_available(&self) {
        loop {
            let changed = self.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            {
                let state = self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.active.is_none() && state.checkpoints_waiting == 0 {
                    return;
                }
            }
            changed.await;
        }
    }

    pub fn start_turn(self: &Arc<Self>) -> Option<(ProjectMemorySyncGuard, CancellationToken)> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if state.active.is_some() || state.checkpoints_waiting != 0 {
            return None;
        }
        let cancel = CancellationToken::new();
        state.active = Some(Some(cancel.clone()));
        Some((ProjectMemorySyncGuard(self.clone()), cancel))
    }

    pub async fn checkpoint(self: &Arc<Self>) -> ProjectMemorySyncGuard {
        {
            let mut state = self
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            state.checkpoints_waiting += 1;
            if let Some(Some(cancel)) = &state.active {
                cancel.cancel();
            }
        }
        let waiter = CheckpointWaiter(self.clone());
        loop {
            let changed = self.changed.notified();
            tokio::pin!(changed);
            changed.as_mut().enable();
            {
                let mut state = self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if state.active.is_none() {
                    state.active = Some(None);
                    drop(state);
                    drop(waiter);
                    return ProjectMemorySyncGuard(self.clone());
                }
            }
            changed.await;
        }
    }
}

pub struct CloseKindGuard {
    gate: Arc<RecoveryGate>,
    session_id: String,
    token: u64,
}

impl Drop for CloseKindGuard {
    fn drop(&mut self) {
        let mut state = self.gate.state.lock().unwrap();
        let holds = state
            .close_holds
            .get_mut(&self.session_id)
            .expect("close hold exists");
        holds.retain(|(token, _)| *token != self.token);
        if holds.is_empty() {
            state.close_holds.remove(&self.session_id);
        }
    }
}

impl RecoveryGateState {
    fn close_kind(&self, session_id: &str) -> Option<CloseKind> {
        move_machine::active_close_kind(
            self.close_holds
                .get(session_id)
                .into_iter()
                .flatten()
                .map(|(_, kind)| *kind),
        )
    }
}

impl RecoveryGate {
    pub fn acquire_close_kind(
        self: &Arc<Self>,
        session_id: &str,
        kind: CloseKind,
    ) -> CloseKindGuard {
        let mut state = self.state.lock().unwrap();
        let token = state.next_close_token;
        state.next_close_token = token.checked_add(1).expect("close token overflow");
        state
            .close_holds
            .entry(session_id.to_owned())
            .or_default()
            .push((token, kind));
        CloseKindGuard {
            gate: self.clone(),
            session_id: session_id.to_owned(),
            token,
        }
    }

    pub fn close_kind(&self, session_id: &str) -> Option<CloseKind> {
        self.state.lock().unwrap().close_kind(session_id)
    }

    pub fn close_snapshot(&self) -> BTreeMap<String, CloseKind> {
        let state = self.state.lock().unwrap();
        state
            .close_holds
            .keys()
            .filter_map(|id| state.close_kind(id).map(|kind| (id.clone(), kind)))
            .collect()
    }
}

impl RecoveryGate {
    pub fn project_memory_sync_slot(&self, session_id: &str) -> Arc<ProjectMemorySyncSlot> {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let entry = state.memory_sync.entry(session_id.to_owned()).or_default();
        if let Some(slot) = entry.upgrade() {
            return slot;
        }
        let slot = Arc::new(ProjectMemorySyncSlot::default());
        *entry = Arc::downgrade(&slot);
        slot
    }
}

/// Reviews exclude automatic work except accepted replies, but cannot hold
/// up a person's lifecycle or daemon handoff. Their worker work survives it.
#[derive(Clone, Copy, PartialEq, Eq)]
enum ReservationKind {
    Foreground,
    ForegroundDelegationDrain,
    Review,
}
impl ReservationKind {
    fn runs_beside(self, other: Self) -> bool {
        self == Self::Review || other == Self::Review
    }
}
struct Reservation {
    identity: Arc<()>,
    label: &'static str,
    kind: ReservationKind,
}

struct BackgroundHolder {
    work: BackgroundWork,
    /// Upgrade preparation widening for its swap: work that cannot run beside
    /// a swap is refused at once, while work already beside it finishes.
    widening: bool,
    cancelled: Arc<AtomicBool>,
}

impl BackgroundHolder {
    /// What newcomers must be able to run beside, and what refusals name.
    fn claim(&self) -> BackgroundWork {
        if self.widening {
            BackgroundWork::WorkerReplacement
        } else {
            self.work
        }
    }
}

impl RecoveryGate {
    /// Run disposable background work under the session's background
    /// admission. Lifecycle reservations preempt it before they touch the
    /// worker. Dropping the future also releases admission.
    pub async fn run_background<T>(
        self: &Arc<Self>,
        session_id: &str,
        kind: BackgroundWork,
        work: impl std::future::Future<Output = T>,
    ) -> Option<T> {
        self.run_background_owned(session_id, kind, |_| work).await
    }

    /// `run_background` for work that outlives the future awaiting it, such as
    /// a job queued on a session actor: `work` receives the admission and may
    /// hand it to that job, which then holds the slot until it has finished or
    /// been dropped, whether or not the awaiting future is still there.
    pub async fn run_background_owned<T, F: std::future::Future<Output = T>>(
        self: &Arc<Self>,
        session_id: &str,
        kind: BackgroundWork,
        work: impl FnOnce(RecoveryAttempt) -> F,
    ) -> Option<T> {
        let admission = match self.try_start(session_id, kind) {
            Ok(admission) => admission,
            Err(refusal) => {
                tracing::debug!(session_id, holders = ?refusal.holders, "background work deferred");
                return None;
            }
        };
        let cancelled = admission.cancellation();
        // Held here as well, so work that ignores the admission still runs
        // under it for as long as this future lives.
        let _admission = admission.clone();
        let work = work(admission);
        tokio::select! {
            biased;
            () = wait_until_cancelled(&cancelled) => None,
            result = work => Some(result),
        }
    }

    pub fn reserve(self: &Arc<Self>, session_id: &str) -> RecoveryReservation {
        RecoveryReservation {
            _admission: self.reserve_labelled(session_id, "foreground operation"),
        }
    }

    fn reserve_labelled(
        self: &Arc<Self>,
        session_id: &str,
        label: &'static str,
    ) -> ForegroundAdmission {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        self.reserve_locked(&mut state, session_id, label, ReservationKind::Foreground)
    }

    fn reserve_locked(
        self: &Arc<Self>,
        state: &mut RecoveryGateState,
        session_id: &str,
        label: &'static str,
        kind: ReservationKind,
    ) -> ForegroundAdmission {
        let identity = Arc::new(());
        state
            .reservations
            .entry(session_id.to_owned())
            .or_default()
            .push(Reservation {
                identity: identity.clone(),
                label,
                kind,
            });
        ForegroundAdmission(Arc::new(ForegroundHolder {
            label,
            identity,
            session_id: session_id.to_owned(),
            gate: self.clone(),
        }))
    }

    pub async fn enter_foreground(
        self: &Arc<Self>,
        session_id: &str,
        label: &'static str,
        _origin: LifecycleOrigin,
        cancelled: &AtomicBool,
        notices: &(impl crate::targets::CommandExecutor + Sync),
    ) -> anyhow::Result<ForegroundAdmission> {
        self.enter(
            session_id,
            label,
            cancelled,
            notices,
            ReservationKind::Foreground,
        )
        .await
    }

    /// Claim a foreground admission without waiting or preempting anyone.
    ///
    /// A review reservation shares the session. A foreground reservation, a
    /// delegation drain, background holders, a relay lease, a closed gate, or
    /// a daemon handoff refuse at once. Background work keeps running.
    pub fn try_enter_foreground(
        self: &Arc<Self>,
        session_id: &str,
        label: &'static str,
        _origin: LifecycleOrigin,
    ) -> Result<ForegroundAdmission, Refusal> {
        if crate::upgrade::is_draining() {
            return Err(Refusal::draining());
        }
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(refusal) = Self::foreground_try_refusal(&state, session_id) {
            return Err(refusal);
        }
        Ok(self.reserve_locked(&mut state, session_id, label, ReservationKind::Foreground))
    }

    /// Reviews exclude background work except delegation replies without preempting it. They share
    /// the session with foreground lifecycles, whose worker actions already
    /// cancel or refuse overlapping review capture/selection requests.
    pub async fn reserve_when_idle(self: &Arc<Self>, session_id: &str) -> RecoveryReservation {
        let admission = self
            .enter(
                session_id,
                "turn review",
                &AtomicBool::new(false),
                &crate::targets::ProcessExecutor,
                ReservationKind::Review,
            )
            .await
            .expect("an uncancelled review admission retains its publication");
        RecoveryReservation {
            _admission: admission,
        }
    }

    async fn enter(
        self: &Arc<Self>,
        session_id: &str,
        label: &'static str,
        cancelled: &AtomicBool,
        notices: &(impl crate::targets::CommandExecutor + Sync),
        kind: ReservationKind,
    ) -> anyhow::Result<ForegroundAdmission> {
        let mut busy = self.subscribe();
        let mut reservation = None;
        let mut previous = Vec::new();
        loop {
            anyhow::ensure!(
                !cancelled.load(Ordering::Acquire) && !notices.cancellation_requested(),
                "operation cancelled while waiting for session admission"
            );
            let holders = {
                let mut state = self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if reservation.is_none()
                    // A waiting review does not preempt background work, so
                    // compatible work must remain admissible until the review
                    // can start.
                    && (kind == ReservationKind::Foreground || !state.busy.contains_key(session_id))
                    && !state
                        .reservations
                        .get(session_id)
                        .into_iter()
                        .flatten()
                        .any(|holder| !kind.runs_beside(holder.kind))
                {
                    reservation = Some(self.reserve_locked(&mut state, session_id, label, kind));
                    if kind == ReservationKind::Foreground
                        && let Some(holders) = state.busy.get(session_id)
                    {
                        for holder in holders {
                            holder.cancelled.store(true, Ordering::Release);
                        }
                    }
                }
                let mut holders = state
                    .busy
                    .get(session_id)
                    .into_iter()
                    .flatten()
                    .map(|holder| holder.claim().label())
                    .collect::<Vec<_>>();
                if reservation.is_none() {
                    holders.extend(
                        state
                            .reservations
                            .get(session_id)
                            .into_iter()
                            .flatten()
                            .filter(|holder| !kind.runs_beside(holder.kind))
                            .map(|holder| holder.label),
                    );
                }
                holders
            };
            if holders.is_empty()
                && let Some(reservation) = reservation.take()
            {
                return Ok(reservation);
            }
            if holders != previous {
                notices.notify_notice(&format!("Waiting for {} to stop", holders.join(" and ")));
                previous = holders;
            }
            tokio::select! {
                result = busy.changed() => { result?; }
                () = async {
                    while !cancelled.load(Ordering::Acquire) && !notices.cancellation_requested() {
                        tokio::time::sleep(std::time::Duration::from_millis(25)).await;
                    }
                } => {}
            }
        }
    }

    fn release(&self, session_id: &str, identity: &Arc<()>) {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(holders) = state.reservations.get_mut(session_id) {
            holders.retain(|holder| !Arc::ptr_eq(&holder.identity, identity));
            if holders.is_empty() {
                state.reservations.remove(session_id);
            }
            self.publish_busy(&state);
        }
    }

    /// Claims the session for `kind` with an identity-bearing guard whose
    /// cancellation flag the executor watches, or a labelled refusal when work that `kind`
    /// cannot run beside or a reservation already holds it, or a daemon
    /// upgrade is waiting.
    ///
    /// The work does not hold up a daemon upgrade: it is cancelled when the
    /// daemon exits, and the next daemon starts it again. Starting it while a
    /// handoff waits would only waste it.
    pub fn try_start(
        self: &Arc<Self>,
        session_id: &str,
        kind: BackgroundWork,
    ) -> Result<RecoveryAttempt, Refusal> {
        if crate::upgrade::is_draining() {
            return Err(Refusal::draining());
        }
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(refusal) = Self::session_refusal(&state, session_id, kind, None) {
            return Err(refusal);
        }
        let cancelled = Arc::new(AtomicBool::new(false));
        state
            .busy
            .entry(session_id.to_owned())
            .or_default()
            .push(BackgroundHolder {
                work: kind,
                widening: false,
                cancelled: cancelled.clone(),
            });
        self.publish_busy(&state);
        Ok(RecoveryAttempt(Arc::new(RecoveryAdmission {
            gate: self.clone(),
            session_id: session_id.to_owned(),
            cancelled,
        })))
    }

    fn finish(&self, session_id: &str, identity: &Arc<AtomicBool>) {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let Some(holders) = state.busy.get_mut(session_id) else {
            return;
        };
        let before = holders.len();
        holders.retain(|holder| !Arc::ptr_eq(&holder.cancelled, identity));
        if holders.len() == before {
            return;
        }
        if holders.is_empty() {
            state.busy.remove(session_id);
        }
        self.publish_busy(&state);
    }

    fn publish_busy(&self, state: &RecoveryGateState) {
        self.busy.send_replace(state.busy.keys().cloned().collect());
    }

    pub fn is_closed(&self) -> bool {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .closed
    }

    pub async fn closed(&self) {
        loop {
            let notified = self.closed.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            if self.is_closed() {
                return;
            }
            notified.await;
        }
    }

    pub fn subscribe(&self) -> watch::Receiver<BTreeSet<String>> {
        self.busy.subscribe()
    }

    pub fn is_busy(&self, session_id: &str) -> bool {
        self.state
            .lock()
            .unwrap_or_else(|error| error.into_inner())
            .busy
            .contains_key(session_id)
    }

    /// Foreground reservation labels for `session_id`.
    ///
    /// `try_enter_foreground` reports daemon handoff before it looks at this
    /// session, so a test that has closed the upgrade gate cannot use that
    /// call to see whether the session admission was released.
    #[doc(hidden)]
    pub fn foreground_reservation_labels(&self, session_id: &str) -> Vec<&'static str> {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .reservations
            .get(session_id)
            .map(|holders| {
                holders
                    .iter()
                    .filter(|holder| holder.kind == ReservationKind::Foreground)
                    .map(|holder| holder.label)
                    .collect()
            })
            .unwrap_or_default()
    }

    /// Why `kind` cannot hold `session_id` now. `except` is an admission that
    /// already holds the session and is being widened; it never refuses itself.
    fn session_refusal(
        state: &RecoveryGateState,
        session_id: &str,
        kind: BackgroundWork,
        except: Option<&Arc<AtomicBool>>,
    ) -> Option<Refusal> {
        let others = || {
            state
                .busy
                .get(session_id)
                .into_iter()
                .flatten()
                .filter(move |holder| except.is_none_or(|own| !Arc::ptr_eq(&holder.cancelled, own)))
        };
        // Replies finish the work a review accepted and the work a foreground
        // Move explicitly yields to while draining. Neither reservation can
        // defer these completions for the lifetime of the review/drain.
        // Preparation never takes the relay, so another holder's lease does
        // not keep it out.
        if state.closed
            || (state.leases.contains_key(session_id) && kind.acts_on_worker())
            || state
                .reservations
                .get(session_id)
                .into_iter()
                .flatten()
                .any(|holder| match holder.kind {
                    ReservationKind::Foreground => true,
                    ReservationKind::Review => !matches!(
                        kind,
                        BackgroundWork::DelegationDelivery
                            | BackgroundWork::RelayRecovery
                            | BackgroundWork::WorkerObservation
                    ),
                    ReservationKind::ForegroundDelegationDrain => {
                        kind != BackgroundWork::DelegationDelivery
                    }
                })
            || others().any(|holder| !kind.runs_beside(holder.claim()))
        {
            let mut holders = others()
                .map(|holder| holder.claim().label())
                .collect::<Vec<_>>();
            holders.extend(
                state
                    .reservations
                    .get(session_id)
                    .into_iter()
                    .flatten()
                    .map(|holder| holder.label),
            );
            if state.closed {
                holders.push("daemon shutdown");
            }
            let worker_owned = state
                .reservations
                .get(session_id)
                .into_iter()
                .flatten()
                .any(|holder| holder.kind == ReservationKind::Foreground)
                || others().any(|holder| holder.work == BackgroundWork::WorkerReplacement);
            return Some(Refusal {
                cause: if state.closed {
                    RefusalCause::Closed
                } else {
                    RefusalCause::SessionHeld
                },
                holders,
                worker_owned,
            });
        }
        None
    }

    /// Observe whether background work would currently be refused, without
    /// admitting it. This snapshot must not be used to authorize work.
    pub fn background_refusal(&self, session_id: &str, kind: BackgroundWork) -> Option<Refusal> {
        if crate::upgrade::is_draining() {
            return Some(Refusal::draining());
        }
        let state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        Self::session_refusal(&state, session_id, kind, None)
    }

    /// Whether a non-waiting foreground admission can start. Reviews do not
    /// count: they share the session with a person's lifecycle.
    fn foreground_try_refusal(state: &RecoveryGateState, session_id: &str) -> Option<Refusal> {
        let reservations = state.reservations.get(session_id);
        let blocking_reservation = reservations
            .into_iter()
            .flatten()
            .any(|holder| !ReservationKind::Foreground.runs_beside(holder.kind));
        let busy = state
            .busy
            .get(session_id)
            .is_some_and(|holders| !holders.is_empty());
        let leased = state.leases.contains_key(session_id);
        if !(state.closed || leased || blocking_reservation || busy) {
            return None;
        }
        let mut holders = state
            .busy
            .get(session_id)
            .into_iter()
            .flatten()
            .map(|holder| holder.claim().label())
            .collect::<Vec<_>>();
        holders.extend(
            reservations
                .into_iter()
                .flatten()
                .filter(|holder| !ReservationKind::Foreground.runs_beside(holder.kind))
                .map(|holder| holder.label),
        );
        if let Some(label) = state.leases.get(session_id) {
            holders.push(*label);
        }
        if state.closed {
            holders.push("daemon shutdown");
        }
        let worker_owned = reservations
            .into_iter()
            .flatten()
            .any(|holder| holder.kind == ReservationKind::Foreground)
            || state
                .busy
                .get(session_id)
                .into_iter()
                .flatten()
                .any(|holder| holder.work == BackgroundWork::WorkerReplacement);
        Some(Refusal {
            cause: if state.closed {
                RefusalCause::Closed
            } else {
                RefusalCause::SessionHeld
            },
            holders,
            worker_owned,
        })
    }

    /// Observe the same admission decision without claiming resources. A
    /// global publication can wake this; only this session's release returns.
    pub async fn wait_for_background_release(
        &self,
        session_id: &str,
        kind: BackgroundWork,
        changed: &mut watch::Receiver<BTreeSet<String>>,
    ) -> bool {
        loop {
            let refusal = Self::session_refusal(
                &self
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner),
                session_id,
                kind,
                None,
            );
            match refusal.map(|r| r.cause) {
                None => return true,
                Some(RefusalCause::Closed) => return false,
                _ => {
                    if changed.changed().await.is_err() {
                        return false;
                    }
                }
            }
        }
    }

    /// Reviews coexist with foreground lifecycles, so their exchanges wait
    /// for the owner's physical lease return before trying the worker again.
    pub async fn wait_for_lease_return(
        &self,
        session_id: &str,
        changed: &mut watch::Receiver<BTreeSet<String>>,
    ) -> anyhow::Result<()> {
        let held = Self::session_refusal(
            &self
                .state
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner),
            session_id,
            BackgroundWork::WorkerObservation,
            None,
        )
        .is_some();
        anyhow::ensure!(
            held || changed.has_changed()?,
            "worker reported lifecycle contention without an owner for session {session_id}"
        );
        anyhow::ensure!(
            self.wait_for_background_release(
                session_id,
                BackgroundWork::WorkerObservation,
                changed
            )
            .await,
            "session owner is closed"
        );
        Ok(())
    }

    /// Asks all in-flight work for this session, if any, to stop.
    pub fn cancel_busy(&self, session_id: &str) {
        if let Some(holders) = self
            .state
            .lock()
            .unwrap_or_else(|error| error.into_inner())
            .busy
            .get(session_id)
        {
            for holder in holders {
                holder.cancelled.store(true, Ordering::Release);
            }
        }
    }

    /// Close background admission and cancel every admitted attempt in one transition.
    /// Existing guards retain ownership until their executors have settled.
    pub fn close(&self) {
        let mut state = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.closed = true;
        for holder in state.busy.values().flatten() {
            holder.cancelled.store(true, Ordering::Release);
        }
        self.publish_busy(&state);
        self.closed.notify_waiters();
    }

    pub fn busy_sessions(&self) -> BTreeSet<String> {
        self.state
            .lock()
            .unwrap_or_else(|error| error.into_inner())
            .busy
            .keys()
            .cloned()
            .collect()
    }
}

/// The cancel flag also identifies this particular admission. Only its owner
/// can release the slot, including when an executor or coordinator unwinds.
#[derive(Clone)]
pub struct RecoveryAttempt(Arc<RecoveryAdmission>);

struct RecoveryAdmission {
    gate: Arc<RecoveryGate>,
    session_id: String,
    cancelled: Arc<AtomicBool>,
}

impl RecoveryAttempt {
    pub fn cancellation(&self) -> Arc<AtomicBool> {
        self.0.cancelled.clone()
    }

    /// This admission's holder in `state`, which exists for as long as the
    /// admission lives.
    fn holder<'a>(&self, state: &'a mut RecoveryGateState) -> Option<&'a mut BackgroundHolder> {
        state
            .busy
            .get_mut(&self.0.session_id)
            .into_iter()
            .flatten()
            .find(|holder| Arc::ptr_eq(&holder.cancelled, &self.0.cancelled))
    }

    /// The kind this admission holds the session for now.
    pub fn work(&self) -> BackgroundWork {
        let mut state = self
            .0
            .gate
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        self.holder(&mut state)
            .expect("an admission holds its session slot for as long as it lives")
            .work
    }

    /// Whether this admission may take the relay or a worker permit.
    pub fn may_act_on_worker(&self) -> bool {
        self.work().acts_on_worker()
    }

    /// Widen this upgrade-preparation admission for its worker swap, which
    /// shares the session with nothing, by the same identity.
    ///
    /// From the first call, work that cannot run beside a swap is refused, so
    /// the wait only shrinks; work already beside it finishes and is never
    /// cancelled. It ends with a refusal when a lifecycle operation cancels
    /// this admission, the gate closes, or a daemon handoff starts. Only
    /// preparation widens: any other kind is refused, naming itself.
    pub async fn widen_for_swap(&self) -> Result<(), Refusal> {
        const SWAP: BackgroundWork = BackgroundWork::WorkerReplacement;
        /// Newcomers are refused only while this wait lives.
        struct Widening<'a>(&'a RecoveryAttempt);
        impl Drop for Widening<'_> {
            fn drop(&mut self) {
                let gate = &self.0.0.gate;
                let mut state = gate
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                if let Some(holder) = self.0.holder(&mut state)
                    && std::mem::take(&mut holder.widening)
                {
                    gate.publish_busy(&state);
                }
            }
        }
        let gate = &self.0.gate;
        let mut changed = gate.subscribe();
        let _widening = Widening(self);
        loop {
            {
                let mut state = gate
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                let session_id = &self.0.session_id;
                // Only work admitted beside preparation is waited for; a
                // reservation or a closed gate ends the widening.
                let ends = if crate::upgrade::is_draining() {
                    Some(Refusal::draining())
                } else if self.0.cancelled.load(Ordering::Acquire) {
                    Some(Refusal {
                        cause: RefusalCause::SessionHeld,
                        holders: vec!["cancellation"],
                        worker_owned: false,
                    })
                } else if state.closed || state.reservations.contains_key(session_id) {
                    RecoveryGate::session_refusal(&state, session_id, SWAP, Some(&self.0.cancelled))
                } else {
                    None
                };
                if let Some(refusal) = ends {
                    return Err(refusal);
                }
                let waiting = RecoveryGate::session_refusal(
                    &state,
                    session_id,
                    SWAP,
                    Some(&self.0.cancelled),
                )
                .is_some();
                let holder = self
                    .holder(&mut state)
                    .expect("an admission holds its session slot for as long as it lives");
                match (holder.work, waiting) {
                    (SWAP, _) => return Ok(()),
                    (BackgroundWork::WorkerPreparation, false) => {
                        holder.work = SWAP;
                        holder.widening = false;
                        gate.publish_busy(&state);
                        return Ok(());
                    }
                    (BackgroundWork::WorkerPreparation, true) => {
                        if !std::mem::replace(&mut holder.widening, true) {
                            gate.publish_busy(&state);
                        }
                    }
                    (other, _) => {
                        return Err(Refusal {
                            cause: RefusalCause::SessionHeld,
                            holders: vec![other.label()],
                            worker_owned: false,
                        });
                    }
                }
            }
            tokio::select! {
                result = changed.changed() => {
                    result.expect("the gate outlives the admissions it publishes for");
                }
                () = wait_until_cancelled(&self.0.cancelled) => {}
            }
        }
    }

    /// Both the waiter and blocking executor own admission. Aborting the waiter
    /// cannot release a running executor; a panicking executor cannot release
    /// its slot before the supervisor applies the failure outcome.
    pub async fn run_blocking<T: Send + 'static>(
        self,
        work: impl FnOnce(RecoveryAttempt) -> T + Send + 'static,
    ) -> (Result<T, tokio::task::JoinError>, Self) {
        let executing = self.clone();
        let result = crate::runtime::spawn_blocking(move || work(executing)).await;
        (result, self)
    }
}

impl std::ops::Deref for RecoveryAttempt {
    type Target = AtomicBool;
    fn deref(&self) -> &AtomicBool {
        &self.0.cancelled
    }
}

impl Drop for RecoveryAdmission {
    fn drop(&mut self) {
        self.gate.finish(&self.session_id, &self.cancelled);
    }
}

/// An admitted operation, explicitly carried across executor boundaries.
#[derive(Clone)]
pub enum SessionAdmission {
    Foreground(ForegroundAdmission),
    Background(RecoveryAttempt),
}

pub trait HoldsSession: Send + Sync {
    fn admission(&self) -> SessionAdmission;
}
impl HoldsSession for ForegroundAdmission {
    fn admission(&self) -> SessionAdmission {
        SessionAdmission::Foreground(self.clone())
    }
}
impl HoldsSession for RecoveryAttempt {
    fn admission(&self) -> SessionAdmission {
        SessionAdmission::Background(self.clone())
    }
}
impl HoldsSession for SessionAdmission {
    fn admission(&self) -> SessionAdmission {
        self.clone()
    }
}
impl SessionAdmission {
    pub fn gate_and_session(&self) -> (&Arc<RecoveryGate>, &str) {
        match self {
            Self::Foreground(a) => (&a.0.gate, &a.0.session_id),
            Self::Background(a) => (&a.0.gate, &a.0.session_id),
        }
    }
    pub fn session_id(&self) -> &str {
        self.gate_and_session().1
    }

    pub fn drain_delegation(&self) -> anyhow::Result<ForegroundDelegationDrain> {
        let Self::Foreground(admission) = self else {
            anyhow::bail!("delegation drain requires foreground ownership");
        };
        let mut state = admission
            .0
            .gate
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let holder = state
            .reservations
            .get_mut(&admission.0.session_id)
            .into_iter()
            .flatten()
            .find(|holder| Arc::ptr_eq(&holder.identity, &admission.0.identity))
            .ok_or_else(|| anyhow::anyhow!("foreground admission has ended"))?;
        anyhow::ensure!(
            holder.kind == ReservationKind::Foreground,
            "foreground is already draining delegation"
        );
        holder.kind = ReservationKind::ForegroundDelegationDrain;
        admission.0.gate.publish_busy(&state);
        Ok(ForegroundDelegationDrain(admission.clone()))
    }

    pub async fn lease(&self, session_id: &str) -> anyhow::Result<RelayLeaseAdmission> {
        let (gate, admitted_session) = self.gate_and_session();
        anyhow::ensure!(
            session_id == admitted_session,
            "relay lease admission belongs to another session"
        );
        let mut changed = gate.subscribe();
        loop {
            {
                let mut state = gate
                    .state
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                let label = match self {
                    Self::Foreground(a) => {
                        let holder = state
                            .reservations
                            .get(session_id)
                            .into_iter()
                            .flatten()
                            .find(|holder| Arc::ptr_eq(&holder.identity, &a.0.identity))
                            .ok_or_else(|| anyhow::anyhow!("foreground admission has ended"))?;
                        anyhow::ensure!(
                            holder.kind == ReservationKind::Foreground,
                            "foreground relay ownership is yielded to delegation drain"
                        );
                        a.0.label
                    }
                    Self::Background(a) => {
                        let holder = a
                            .holder(&mut state)
                            .ok_or_else(|| anyhow::anyhow!("relay lease admission has ended"))?;
                        anyhow::ensure!(
                            !holder.cancelled.load(Ordering::Acquire),
                            "{} was cancelled before taking its relay lease",
                            holder.work.label()
                        );
                        anyhow::ensure!(
                            holder.work.acts_on_worker(),
                            "{} shares the session and cannot take its relay",
                            holder.work.label()
                        );
                        holder.work.label()
                    }
                };
                if !state.leases.contains_key(session_id)
                    && (!matches!(self, Self::Foreground(_))
                        || !state.busy.contains_key(session_id))
                {
                    state.leases.insert(session_id.to_owned(), label);
                    return Ok(RelayLeaseAdmission {
                        admission: self.clone(),
                        label,
                    });
                }
            }
            changed.changed().await?;
        }
    }
}

/// A temporary phase of the same foreground identity. Closing it refuses new
/// delivery and preempts admitted delivery; source reacquisition waits for its
/// holders and leases to return. Drop also closes it on cancellation or unwind.
pub struct ForegroundDelegationDrain(ForegroundAdmission);
impl Drop for ForegroundDelegationDrain {
    fn drop(&mut self) {
        let admission = &self.0.0;
        let mut state = admission
            .gate
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(holder) = state
            .reservations
            .get_mut(&admission.session_id)
            .into_iter()
            .flatten()
            .find(|holder| Arc::ptr_eq(&holder.identity, &admission.identity))
        {
            holder.kind = ReservationKind::Foreground;
        }
        for holder in state.busy.get(&admission.session_id).into_iter().flatten() {
            holder.cancelled.store(true, Ordering::Release);
        }
        admission.gate.publish_busy(&state);
    }
}

/// Retained by the actor until it has applied the lease return. Admission
/// cannot end before the relay is available.
pub struct RelayLeaseAdmission {
    admission: SessionAdmission,
    pub label: &'static str,
}
impl Drop for RelayLeaseAdmission {
    fn drop(&mut self) {
        let (gate, session) = self.admission.gate_and_session();
        let mut state = gate
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        state.leases.remove(session);
        gate.publish_busy(&state);
    }
}
/// Per-session latest-state mailbox shared by the two background policies.
/// A capacity-one wake channel never queues an observation history.
#[derive(Clone)]
pub struct ObservationSender<T> {
    pending: Arc<Mutex<PendingObservations<T>>>,
    wake: mpsc::Sender<()>,
}

pub struct ObservationReceiver<T> {
    pending: Arc<Mutex<PendingObservations<T>>>,
    wake: mpsc::Receiver<()>,
}

struct PendingObservations<T> {
    values: BTreeMap<String, T>,
    ready: VecDeque<String>,
}

pub fn observation_channel<T>() -> (ObservationSender<T>, ObservationReceiver<T>) {
    let pending = Arc::new(Mutex::new(PendingObservations {
        values: BTreeMap::new(),
        ready: VecDeque::new(),
    }));
    let (tx, rx) = mpsc::channel(1);
    (
        ObservationSender {
            pending: pending.clone(),
            wake: tx,
        },
        ObservationReceiver { pending, wake: rx },
    )
}

impl<T> ObservationSender<T> {
    pub fn send(&self, session_id: String, mut observation: T, merge: impl FnOnce(&T, &mut T)) {
        if self.wake.is_closed() {
            return;
        }
        let mut pending = self
            .pending
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if let Some(previous) = pending.values.get(&session_id) {
            merge(previous, &mut observation);
        } else {
            pending.ready.push_back(session_id.clone());
        }
        pending.values.insert(session_id, observation);
        // Full means a wake is already pending. Closure discards disposable observations.
        let _ = self.wake.try_send(());
    }
}

impl<T> ObservationReceiver<T> {
    pub fn try_recv(&mut self) -> Option<T> {
        let mut pending = self
            .pending
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let session = pending.ready.pop_front()?;
        pending.values.remove(&session)
    }

    pub async fn recv(&mut self) -> Option<T> {
        tokio::task::yield_now().await;
        loop {
            if let Some(observation) = self.try_recv() {
                return Some(observation);
            }
            self.wake.recv().await?;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn close_holds_use_per_operation_tokens_and_preserve_dominant_kind() {
        let gate = Arc::new(RecoveryGate::default());
        assert_eq!(gate.close_kind("child"), None);
        let restart = gate.acquire_close_kind("child", CloseKind::Restart);
        assert_eq!(gate.close_kind("child"), Some(CloseKind::Restart));
        let suspend = gate.acquire_close_kind("child", CloseKind::Suspend);
        assert_eq!(gate.close_kind("child"), Some(CloseKind::Suspend));
        let close = gate.acquire_close_kind("child", CloseKind::Close);
        let preempting_close = gate.acquire_close_kind("child", CloseKind::Close);
        drop(suspend);
        drop(close);
        assert_eq!(gate.close_kind("child"), Some(CloseKind::Close));
        assert_eq!(gate.close_snapshot().get("child"), Some(&CloseKind::Close));
        drop(preempting_close);
        assert_eq!(gate.close_kind("child"), Some(CloseKind::Restart));
        drop(restart);
        assert_eq!(gate.close_kind("child"), None);
        assert!(gate.close_snapshot().is_empty());
    }

    #[tokio::test]
    async fn lifecycle_reservation_preempts_background_work_before_releasing_admission() {
        let gate = Arc::new(RecoveryGate::default());
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let task = crate::runtime::spawn({
            let gate = gate.clone();
            async move {
                gate.run_background("child", BackgroundWork::DelegationDelivery, async {
                    started_tx.send(()).unwrap();
                    std::future::pending::<()>().await;
                })
                .await
            }
        });
        started_rx.await.unwrap();
        let reservation = gate.reserve("child");
        assert!(gate.is_busy("child"));
        gate.cancel_busy("child");
        assert!(
            tokio::time::timeout(std::time::Duration::from_secs(1), task)
                .await
                .unwrap()
                .unwrap()
                .is_none()
        );
        assert!(!gate.is_busy("child"));
        assert!(
            gate.run_background("child", BackgroundWork::DelegationDelivery, async {
                panic!("reserved worker accessed")
            })
            .await
            .is_none()
        );
        assert_eq!(
            gate.run_background("other", BackgroundWork::DelegationDelivery, async { 7 })
                .await,
            Some(7)
        );
        drop(reservation);
        assert_eq!(
            gate.run_background("child", BackgroundWork::DelegationDelivery, async { 9 })
                .await,
            Some(9)
        );
    }

    #[tokio::test]
    async fn aborting_background_task_releases_worker_admission() {
        let gate = Arc::new(RecoveryGate::default());
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let task = crate::runtime::spawn({
            let gate = gate.clone();
            async move {
                gate.run_background("child", BackgroundWork::DelegationDelivery, async {
                    started_tx.send(()).unwrap();
                    std::future::pending::<()>().await;
                })
                .await
            }
        });
        started_rx.await.unwrap();
        assert!(
            gate.run_background("child", BackgroundWork::DelegationDelivery, async { 1 })
                .await
                .is_none()
        );
        task.abort();
        assert!(task.await.unwrap_err().is_cancelled());
        assert_eq!(
            gate.run_background("child", BackgroundWork::DelegationDelivery, async { 2 })
                .await,
            Some(2)
        );
    }
    #[test]
    fn closing_gate_cancels_admitted_work_and_refuses_late_admission() {
        for _ in 0..100 {
            let gate = Arc::new(RecoveryGate::default());
            let worker_gate = gate.clone();
            let worker = std::thread::spawn(move || {
                worker_gate.try_start("session", BackgroundWork::DelegationDelivery)
            });
            gate.close();
            if let Ok(attempt) = worker.join().unwrap() {
                assert!(attempt.load(Ordering::Acquire));
                assert!(gate.is_busy("session"));
                drop(attempt);
            }
            assert!(
                gate.try_start("late", BackgroundWork::DelegationDelivery)
                    .is_err()
            );
            assert!(gate.busy_sessions().is_empty());
        }
    }

    #[test]
    fn old_attempt_identity_cannot_release_a_replacement() {
        let gate = Arc::new(RecoveryGate::default());
        let old = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let identity = old.cancellation();
        drop(old);
        let replacement = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        gate.finish("session", &identity);
        assert!(gate.is_busy("session"));
        drop(replacement);
        assert!(!gate.is_busy("session"));
    }

    #[test]
    fn busy_publication_tracks_concurrent_session_transitions() {
        let gate = Arc::new(RecoveryGate::default());
        let view = gate.subscribe();
        std::thread::scope(|scope| {
            for session in 0..8 {
                let gate = gate.clone();
                scope.spawn(move || {
                    for _ in 0..1000 {
                        drop(
                            gate.try_start(
                                &session.to_string(),
                                BackgroundWork::DelegationDelivery,
                            )
                            .unwrap(),
                        );
                    }
                });
            }
        });
        assert_eq!(*view.borrow(), gate.busy_sessions());
        assert!(view.borrow().is_empty());
    }

    #[tokio::test]
    async fn aborting_a_blocking_waiter_keeps_admission_until_executor_settles() {
        let gate = Arc::new(RecoveryGate::default());
        let attempt = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let (finish_tx, finish_rx) = std::sync::mpsc::channel();
        let waiter = crate::runtime::spawn(attempt.run_blocking(move |_| {
            started_tx.send(()).unwrap();
            finish_rx.recv().unwrap();
        }));
        started_rx.await.unwrap();
        waiter.abort();
        assert!(matches!(waiter.await, Err(error) if error.is_cancelled()));
        assert!(gate.is_busy("session"));
        gate.close();
        finish_tx.send(()).unwrap();
        let mut busy = gate.subscribe();
        tokio::time::timeout(
            std::time::Duration::from_secs(5),
            busy.wait_for(|sessions| sessions.is_empty()),
        )
        .await
        .unwrap()
        .unwrap();
    }

    #[tokio::test]
    async fn panicking_executor_retains_admission_until_failure_is_settled() {
        let gate = Arc::new(RecoveryGate::default());
        let attempt = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let (result, settlement) = attempt
            .run_blocking::<()>(|_| panic!("executor failed"))
            .await;
        assert!(result.unwrap_err().is_panic());
        assert!(
            gate.try_start("session", BackgroundWork::DelegationDelivery)
                .is_err()
        );
        drop(settlement);
        assert!(
            gate.try_start("session", BackgroundWork::DelegationDelivery)
                .is_ok()
        );
    }

    #[tokio::test]
    async fn coalesced_observations_keep_independent_sessions_fair() {
        let (sender, mut receiver) = observation_channel();
        for value in 0..100_000 {
            sender.send("a".into(), value, |_, _| {});
        }
        sender.send("b".into(), 7, |_, _| {});
        assert_eq!(receiver.recv().await, Some(99_999));
        sender.send("a".into(), 100_000, |_, _| {});
        assert_eq!(receiver.recv().await, Some(7));
        assert_eq!(receiver.recv().await, Some(100_000));
        assert!(receiver.try_recv().is_none());
        drop(sender);
        assert_eq!(receiver.recv().await, None);
    }

    /// A review waits for background delivery already running, then holds the
    /// session so no worker upgrade can start until it is done.
    // Hard-won: 352a87453: a review hold blocked foreground work and daemon handoff.
    #[tokio::test]
    async fn reserving_when_idle_waits_for_running_work_then_blocks_new_work() {
        let gate = Arc::new(RecoveryGate::default());
        let copy = gate
            .try_start("session-1", BackgroundWork::DelegationDelivery)
            .expect("the slot starts free");
        let mut waiter = Box::pin(gate.reserve_when_idle("session-1"));
        assert!(futures::poll!(&mut waiter).is_pending());
        assert!(!copy.cancellation().load(Ordering::Acquire));
        drop(copy);
        let reservation = tokio::time::timeout(std::time::Duration::from_secs(5), waiter)
            .await
            .expect("the reservation follows all background holders");
        assert!(
            gate.try_start("session-1", BackgroundWork::QuotaScheduling)
                .is_err(),
            "an admitted review excludes new background work"
        );
        assert!(
            gate.try_start("session-1", BackgroundWork::WorkerReplacement)
                .is_err(),
            "no worker upgrade starts while the review holds the session"
        );
        assert!(
            gate.try_start("session-2", BackgroundWork::DelegationDelivery)
                .is_ok(),
            "other sessions are free"
        );
        for kind in [
            BackgroundWork::RelayRecovery,
            BackgroundWork::WorkerObservation,
        ] {
            let repair = gate
                .try_start("session-1", kind)
                .expect("a live review must allow worker repair and readiness settlement");
            assert!(
                gate.try_start("session-1", BackgroundWork::WorkerReplacement)
                    .is_err()
            );
            drop(repair);
        }
        let foreground = gate
            .enter_foreground(
                "session-1",
                "Move",
                crate::recovery_gate::LifecycleOrigin::Person,
                &AtomicBool::new(false),
                &crate::targets::ProcessExecutor,
            )
            .await
            .unwrap();
        drop(reservation);
        let refusal = gate
            .try_start("session-1", BackgroundWork::DelegationDelivery)
            .err()
            .unwrap();
        assert_eq!(
            refusal.holders,
            vec!["Move"],
            "dropping the review must retain the foreground holder's identity"
        );
        drop(foreground);
        assert!(
            gate.try_start("session-1", BackgroundWork::DelegationDelivery)
                .is_ok()
        );
    }

    #[derive(Default)]
    struct Notices(Mutex<Vec<String>>);
    impl crate::targets::CommandExecutor for Notices {
        fn execute_without_deadline(
            &self,
            command: &crate::targets::CommandSpec,
        ) -> anyhow::Result<crate::targets::CommandOutput> {
            self.execute(command)
        }
        fn execute_with_stdin_without_deadline(
            &self,
            _: &crate::targets::CommandSpec,
            _: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<crate::targets::CommandOutput> {
            panic!("admission must not execute a process");
        }
        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }
        fn pause_deadline(&self) -> crate::targets::DeadlinePause {
            crate::targets::DeadlinePause::none()
        }
        fn execute(
            &self,
            _: &crate::targets::CommandSpec,
        ) -> anyhow::Result<crate::targets::CommandOutput> {
            panic!("admission must not execute a process");
        }
        fn notify_notice(&self, notice: &str) {
            self.0.lock().unwrap().push(notice.to_owned());
        }
    }

    #[tokio::test]
    async fn foreground_admission_names_and_waits_for_all_holders_and_releases_cancelled_intents() {
        let gate = Arc::new(RecoveryGate::default());
        let notices = Notices::default();
        let copy = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let cancelled = AtomicBool::new(true);
        assert!(
            gate.enter_foreground(
                "session",
                "Move",
                crate::recovery_gate::LifecycleOrigin::Person,
                &cancelled,
                &notices
            )
            .await
            .is_err()
        );
        assert!(!copy.load(Ordering::Acquire));
        cancelled.store(false, Ordering::Release);
        let mut waiting = Box::pin(gate.enter_foreground(
            "session",
            "Move",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &notices,
        ));
        assert!(futures::poll!(&mut waiting).is_pending());
        let refusal = gate
            .try_start("session", BackgroundWork::WorkerReplacement)
            .err()
            .unwrap();
        assert_eq!(
            notices.0.lock().unwrap().as_slice(),
            &["Waiting for delegation delivery to stop"]
        );
        assert_eq!(refusal.holders, vec!["delegation delivery", "Move"]);
        assert!(copy.load(Ordering::Acquire));
        drop(copy);
        let admission = waiting.await.unwrap();
        let mut second = Box::pin(gate.enter_foreground(
            "session",
            "close",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &notices,
        ));
        assert!(futures::poll!(&mut second).is_pending());
        drop(admission);
        let second = second.await.unwrap();
        assert!(
            gate.try_start("session", BackgroundWork::WorkerReplacement)
                .is_err()
        );
        drop(second);
        let copy = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let mut waiting = Box::pin(gate.enter_foreground(
            "session",
            "Move",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &notices,
        ));
        assert!(futures::poll!(&mut waiting).is_pending());
        cancelled.store(true, Ordering::Release);
        assert!(waiting.await.is_err());
        drop(copy);
        assert!(
            gate.try_start("session", BackgroundWork::WorkerReplacement)
                .is_ok()
        );
    }

    #[tokio::test]
    async fn try_enter_foreground_refuses_without_waiting_or_preempting() {
        let gate = Arc::new(RecoveryGate::default());
        let held = gate.reserve("session");
        let Err(refusal) =
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
        else {
            panic!("a reserved session granted a foreground admission");
        };
        assert_eq!(refusal.cause, RefusalCause::SessionHeld);
        drop(held);
        drop(
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
                .unwrap(),
        );

        let attempt = gate
            .try_start("session", BackgroundWork::WorkerObservation)
            .unwrap();
        let Err(refusal) =
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
        else {
            panic!("background work granted a foreground admission");
        };
        assert_eq!(refusal.cause, RefusalCause::SessionHeld);
        assert!(!attempt.cancellation().load(Ordering::Acquire));
        drop(attempt);
        drop(
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
                .unwrap(),
        );

        let review = gate.reserve_when_idle("session").await;
        drop(
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
                .unwrap(),
        );
        drop(review);

        gate.close();
        let Err(refusal) =
            gate.try_enter_foreground("session", "purge untracked", LifecycleOrigin::Person)
        else {
            panic!("a closed gate granted a foreground admission");
        };
        assert_eq!(refusal.cause, RefusalCause::Closed);
    }

    /// Wait until a newcomer on `session` is refused by a pending swap claim.
    async fn swap_claimed(gate: &Arc<RecoveryGate>) -> Refusal {
        tokio::time::timeout(std::time::Duration::from_secs(5), async {
            loop {
                if let Err(refusal) = gate.try_start("session", BackgroundWork::QuotaScheduling)
                    && refusal.holders.contains(&"worker upgrade")
                {
                    break refusal;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("a pending widening claims the swap")
    }

    // Hard-won: #1601: a worker upgrade held the session's exclusive slot through minutes of preparation, refusing child reports and recovery.
    #[tokio::test]
    async fn upgrade_preparation_shares_the_session_until_its_swap_widens_it() {
        let gate = Arc::new(RecoveryGate::default());
        let upgrade = gate
            .try_start("session", BackgroundWork::WorkerPreparation)
            .unwrap();
        // A child report arrives while the upgrade downloads and stages.
        let delivery = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .expect("delivery runs beside upgrade preparation");
        let lease = SessionAdmission::Background(delivery.clone())
            .lease("session")
            .await
            .unwrap();
        assert!(
            gate.try_start("session", BackgroundWork::WorkerPreparation)
                .is_err(),
            "two upgrades never share a session"
        );
        assert!(!upgrade.may_act_on_worker());
        assert!(
            SessionAdmission::Background(upgrade.clone())
                .lease("session")
                .await
                .is_err(),
            "preparation never takes the relay"
        );

        // The swap waits for the work beside it and cancels nothing. Once it
        // waits, refusals name the swap it claims.
        let widening = crate::runtime::spawn({
            let upgrade = upgrade.clone();
            async move { upgrade.widen_for_swap().await }
        });
        let refusal = swap_claimed(&gate).await;
        assert_eq!(
            refusal.holders,
            vec!["worker upgrade", "delegation delivery"]
        );
        assert!(!widening.is_finished());
        assert!(!delivery.cancellation().load(Ordering::Acquire));
        drop(lease);
        drop(delivery);
        // Before the widening wakes, the session is already closed to
        // newcomers, so none can overtake the swap and the wait only shrinks.
        let Err(refusal) = gate.try_start("session", BackgroundWork::QuotaScheduling) else {
            panic!("a newcomer overtook the pending swap");
        };
        assert_eq!(refusal.holders, vec!["worker upgrade"]);
        widening.await.unwrap().unwrap();
        assert_eq!(upgrade.work(), BackgroundWork::WorkerReplacement);
        assert!(upgrade.may_act_on_worker());
        let Err(refusal) = gate.try_start("session", BackgroundWork::DelegationDelivery) else {
            panic!("work was admitted beside a worker swap");
        };
        assert_eq!(refusal.holders, vec!["worker upgrade"]);
        assert!(refusal.worker_owned);
        drop(upgrade);

        // A lifecycle operation ends a pending widening and takes the session.
        let upgrade = gate
            .try_start("session", BackgroundWork::WorkerPreparation)
            .unwrap();
        let delivery = gate
            .try_start("session", BackgroundWork::DelegationDelivery)
            .unwrap();
        let widening = crate::runtime::spawn({
            let upgrade = upgrade.clone();
            async move { upgrade.widen_for_swap().await }
        });
        swap_claimed(&gate).await;
        let lifecycle = crate::runtime::spawn({
            let gate = gate.clone();
            async move {
                gate.enter_foreground(
                    "session",
                    "suspend",
                    LifecycleOrigin::Person,
                    &AtomicBool::new(false),
                    &crate::targets::ProcessExecutor,
                )
                .await
                .unwrap()
            }
        });
        assert!(widening.await.unwrap().is_err());
        assert_eq!(upgrade.work(), BackgroundWork::WorkerPreparation);
        drop(upgrade);
        drop(delivery);
        drop(lifecycle.await.unwrap());
    }
}
