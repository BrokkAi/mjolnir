//! The daemon's one capacity poller.
//!
//! Each configured host is probed once per [`crate::pollers::CAPACITY_POLL_INTERVAL`]
//! with one command that samples CPU, memory and the free space on the
//! filesystems Mjolnir writes to. The free space goes to
//! [`mj_controller::target_storage`], which decides whether a host is full; the whole
//! reading goes to the terminal dashboard and web viewer. A host that does
//! not answer holds only its own probe slot, for at most the probe timeout.

use super::*;
use crate::pollers::CapacityProbeSet;
use mj_client::runtime_feed::RuntimeHostCapacity;
use mj_controller::database::RetiredContainerAllocations;
use mj_controller::targets::HostCapacityRow;
use mj_core::config::{MemoryHardLimitReason, container_memory_hard_limit_reason};
use mj_core::snapshot_map::SharedSnapshot;
use mj_core::state::SessionResourceAllocation;
use mj_core::targets::storage::TargetStorageView;
use mj_core::targets::{
    CapacityWindowSummary, DeploymentCapacityKind, DeploymentCapacityUsage, TargetCapacityState,
};

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ContainerCapacityInput {
    pub(crate) target_ids: Vec<String>,
    pub(crate) total: mj_core::state::HostContainerSize,
    /// `total.memory_bytes` is a boot-time pool, not host RAM: no reserve.
    pub(crate) memory_is_pool: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ContainerCapacityCommitment {
    pub(crate) target_ids: Vec<String>,
    pub(crate) allocation: Option<mj_core::state::SessionResourceAllocation>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct ContainerCapacityReservation {
    leases: usize,
    hard_memory: bool,
    /// Destination deployment target and allocation.
    pub(crate) target_ids: Vec<String>,
    pub(crate) allocation: mj_core::state::SessionResourceAllocation,
    /// The running source a same- or cross-host Move has not retired yet.
    pub(crate) source: Option<ContainerCapacityCommitment>,
}

/// Owns one in-memory resume or move reservation until the lifecycle either
/// publishes its durable `Provisioning` record or ends. Joined holders retain
/// that reservation until the last holder finishes.
pub(crate) struct ContainerCapacityLease {
    state: Arc<RuntimeState>,
    session_id: String,
}

/// Keeps create admission locked until its durable record exists, or owns an
/// existing session's reservation through its lifecycle.
pub(crate) struct ContainerAdmission<'a> {
    _guard: Option<tokio::sync::MutexGuard<'a, ()>>,
    _lease: Option<ContainerCapacityLease>,
    pub(crate) warning: Option<String>,
}

impl ContainerAdmission<'_> {
    pub(crate) fn into_lease(self) -> Option<ContainerCapacityLease> {
        self._lease
    }
}

impl Drop for ContainerCapacityLease {
    fn drop(&mut self) {
        let mut reservations = self
            .state
            .container_reservations
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let reservation = reservations
            .get_mut(&self.session_id)
            .expect("a live capacity lease retains its reservation");
        reservation.leases -= 1;
        if reservation.leases == 0 {
            reservations.remove(&self.session_id);
            drop(reservations);
            self.state.publish_revision();
        }
    }
}

type CapacityReadings = BTreeMap<String, CapacityReading>;

const SECONDS_PER_MINUTE: u64 = 60;
const HISTORY_MINUTES: usize = 60;

pub(crate) struct CapacityReading {
    latest: TargetCapacityState,
    minutes: [Option<MinuteCapacityBucket>; HISTORY_MINUTES],
    newest_minute: u64,
}

impl Default for CapacityReading {
    fn default() -> Self {
        Self {
            latest: TargetCapacityState::default(),
            minutes: [const { None }; HISTORY_MINUTES],
            newest_minute: 0,
        }
    }
}

#[derive(Default)]
struct MinuteCapacityBucket {
    minute_epoch: u64,
    first_sample: u64,
    last_sample: u64,
    sample_count: u32,
    cpu_sum: u64,
    cpu_count: u32,
    cpu_max: Option<u8>,
    mem_sum_bytes: u128,
    mem_max_bytes: u64,
}

impl CapacityReading {
    fn apply(
        &mut self,
        kind: DeploymentCapacityKind,
        result: &Result<Option<DeploymentCapacityUsage>, String>,
        sampled_at: u64,
        generation: u64,
    ) {
        self.latest.apply(result, sampled_at, generation);
        if kind != DeploymentCapacityKind::Host {
            return;
        }
        let minute = sampled_at / SECONDS_PER_MINUTE;
        let oldest_minute = self
            .newest_minute
            .max(minute)
            .saturating_sub(HISTORY_MINUTES as u64 - 1);
        if minute > self.newest_minute {
            self.newest_minute = minute;
            for slot in &mut self.minutes {
                if slot
                    .as_ref()
                    .is_some_and(|bucket| bucket.minute_epoch < oldest_minute)
                {
                    *slot = None;
                }
            }
        }
        let Ok(Some(usage)) = result else { return };
        if minute < oldest_minute {
            return;
        }
        let memory = usage.host_memory().used_bytes;
        // The 60 retained minute epochs have distinct slots, including when
        // an epoch reading moves backwards within the window.
        let slot = (minute % HISTORY_MINUTES as u64) as usize;
        let bucket = self.minutes[slot].get_or_insert_with(|| MinuteCapacityBucket {
            minute_epoch: minute,
            first_sample: sampled_at,
            last_sample: sampled_at,
            ..Default::default()
        });
        bucket.first_sample = bucket.first_sample.min(sampled_at);
        bucket.last_sample = bucket.last_sample.max(sampled_at);
        bucket.sample_count += 1;
        if let Some(cpu) = usage.cpu_percent {
            bucket.cpu_sum += u64::from(cpu);
            bucket.cpu_count += 1;
            bucket.cpu_max = bucket.cpu_max.max(Some(cpu));
        }
        bucket.mem_sum_bytes += u128::from(memory);
        bucket.mem_max_bytes = bucket.mem_max_bytes.max(memory);
    }

    fn summary(&self) -> Option<CapacityWindowSummary> {
        let buckets = || self.minutes.iter().flatten();
        let first = buckets().map(|bucket| bucket.first_sample).min()?;
        let last = buckets().map(|bucket| bucket.last_sample).max()?;
        let sample_count = buckets().map(|bucket| bucket.sample_count).sum();
        let cpu_count: u32 = buckets().map(|bucket| bucket.cpu_count).sum();
        let cpu_sum: u64 = buckets().map(|bucket| bucket.cpu_sum).sum();
        let mem_sum: u128 = buckets().map(|bucket| bucket.mem_sum_bytes).sum();
        Some(CapacityWindowSummary {
            window_seconds: last - first + 1,
            sample_count,
            cpu_percent_avg: (cpu_count != 0).then(|| cpu_sum as f64 / f64::from(cpu_count)),
            cpu_percent_max: buckets().filter_map(|bucket| bucket.cpu_max).max(),
            memory_used_bytes_avg: (mem_sum / u128::from(sample_count)) as u64,
            memory_used_bytes_max: buckets()
                .map(|bucket| bucket.mem_max_bytes)
                .max()
                .unwrap_or(0),
        })
    }
}

/// Host rows are retained in runtime history, so build them at most once per
/// input publication. These receivers track only what this projection has seen.
pub(super) struct HostCapacityProjection {
    targets: tokio::sync::watch::Receiver<CapacityProbeSet>,
    states: tokio::sync::watch::Receiver<CapacityReadings>,
    rows: SharedSnapshot<Vec<RuntimeHostCapacity>>,
    storage: SharedSnapshot<Vec<TargetStorageView>>,
}

impl HostCapacityProjection {
    pub(super) fn new(feed: &CapacityFeed) -> Self {
        let mut targets = feed.targets.clone();
        let mut states = feed.states.clone();
        targets.mark_changed();
        states.mark_changed();
        Self {
            targets,
            states,
            rows: SharedSnapshot::default(),
            storage: SharedSnapshot::default(),
        }
    }

    pub(super) fn project(
        &mut self,
    ) -> (
        SharedSnapshot<Vec<RuntimeHostCapacity>>,
        SharedSnapshot<Vec<TargetStorageView>>,
    ) {
        let states = self.states.borrow_and_update();
        let targets = self.targets.borrow_and_update();
        // Keep the reading lock until the storage snapshot is captured. A
        // sample updates both under that lock.
        let storage = mj_controller::target_storage::views_snapshot();
        if states.has_changed() || targets.has_changed() || !storage.ptr_eq(&self.storage) {
            let rows = project_host_rows(&targets, &states, &storage);
            if *self.rows != rows {
                self.rows = rows.into();
            }
            self.storage = storage;
        }
        (self.rows.clone(), self.storage.clone())
    }
}

/// What the capacity service shares with the surfaces that show capacity.
pub(crate) struct CapacityFeed {
    pub(crate) targets: tokio::sync::watch::Receiver<CapacityProbeSet>,
    /// The one owner of each target's last good reading, sample time, latest
    /// failure and empty-fleet answer. The poller updates an entry in a single
    /// `send_modify`, so every reader sees a whole entry.
    pub(crate) states: tokio::sync::watch::Receiver<CapacityReadings>,
    refresh: tokio::sync::watch::Sender<u64>,
}

impl CapacityFeed {
    /// The latest successful reading for the deployment host that contains
    /// `target_id`. A failed probe deliberately leaves the last good total and
    /// observed usage in place; admission can still rely on the durable
    /// committed-allocation count rather than an empty reading.
    pub(crate) fn reading_for_target(
        &self,
        target_id: &str,
    ) -> Option<(
        mj_controller::targets::DeploymentCapacityTarget,
        mj_controller::targets::DeploymentCapacityUsage,
    )> {
        let target = self
            .targets
            .borrow()
            .targets
            .iter()
            .find(|target| target.target_ids.iter().any(|id| id == target_id))?
            .clone();
        let usage = self.states.borrow().get(&target.id)?.latest.usage.clone()?;
        Some((target, usage))
    }

    /// The deployment target containing `target_id`, even when no successful
    /// reading has arrived yet.
    pub(crate) fn target_for(
        &self,
        target_id: &str,
    ) -> Option<mj_controller::targets::DeploymentCapacityTarget> {
        self.targets
            .borrow()
            .targets
            .iter()
            .find(|target| target.target_ids.iter().any(|id| id == target_id))
            .cloned()
    }

    pub(crate) fn usage_for_target(
        &self,
        target_id: &str,
    ) -> Option<mj_controller::targets::DeploymentCapacityUsage> {
        self.reading_for_target(target_id).map(|(_, usage)| usage)
    }

    /// Every host and fleet with its latest reading and storage verdicts.
    pub(crate) fn host_rows(&self) -> Vec<HostCapacityRow> {
        let states = self.states.borrow();
        let targets = self.targets.borrow();
        let storage = mj_controller::target_storage::views_snapshot();
        project_host_rows(&targets, &states, &storage)
            .into_iter()
            .map(|row| row.reading)
            .collect()
    }

    /// Ask for a new reading of every host. The service coalesces requests
    /// and publishes the latest generation together with freshly derived
    /// definitions. Only probes started with those inputs can answer it.
    pub(crate) fn request_refresh(&self) -> bool {
        self.refresh.send_modify(|requested| *requested += 1);
        !self.refresh.is_closed()
    }
}

fn project_host_rows(
    inputs: &CapacityProbeSet,
    states: &CapacityReadings,
    storage: &[TargetStorageView],
) -> Vec<RuntimeHostCapacity> {
    let empty = mj_controller::targets::TargetCapacityState::default();
    inputs
        .targets
        .iter()
        .map(|target| {
            let entry = states.get(&target.id);
            let state = entry.map_or(&empty, |entry| &entry.latest);
            RuntimeHostCapacity {
                reading: HostCapacityRow::new(target, state, storage),
                refreshing: inputs.refreshing(state),
                last_1h: entry.and_then(CapacityReading::summary),
                disk_total_bytes: state
                    .usage
                    .as_ref()
                    .and_then(|usage| usage.disk_total_bytes),
            }
        })
        .collect()
}

/// The shortest gap between two recomputations of the probe targets. Every
/// published revision may change the configured hosts or the live EC2
/// instances, and revisions can arrive many times a second.
const TARGET_REFRESH_GAP: Duration = Duration::from_secs(1);

impl RuntimeState {
    pub(crate) fn capacity_feed(&self) -> Option<&CapacityFeed> {
        self.capacity.get()
    }

    /// The physical CPU and RAM totals for the host containing `target_id`.
    /// A first launch may arrive before the periodic poll has produced a
    /// reading, so this samples the existing deployment target on demand.
    pub(crate) async fn container_capacity_input(
        &self,
        target_id: &str,
    ) -> Result<Option<ContainerCapacityInput>> {
        let Some(feed) = self.capacity_feed() else {
            return Ok(None);
        };
        let Some(target) = feed.target_for(target_id) else {
            return Ok(None);
        };
        if target.kind != mj_controller::targets::DeploymentCapacityKind::Host {
            return Ok(None);
        }
        let usage = match feed.usage_for_target(target_id) {
            Some(usage) => usage,
            None => crate::pollers::sample_capacity_target(target.clone())
                .await?
                .with_context(|| {
                    format!("no CPU and memory reading is available for target {target_id:?}")
                })?,
        };
        Ok(Some(ContainerCapacityInput {
            target_ids: target.target_ids,
            total: mj_core::state::HostContainerSize {
                cpus: usage.logical_cores,
                memory_bytes: usage.memory_total_bytes,
            },
            memory_is_pool: usage.memory_pool,
        }))
    }

    pub(crate) fn container_capacity_reservations(
        &self,
    ) -> BTreeMap<String, ContainerCapacityReservation> {
        self.container_reservations
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .clone()
    }

    #[cfg(test)]
    pub(crate) fn reserve_container_capacity(
        self: &Arc<Self>,
        session_id: &str,
        input: &ContainerCapacityInput,
        allocation: mj_core::state::SessionResourceAllocation,
    ) -> ContainerCapacityLease {
        self.reserve_move_capacity_lease(session_id, input, allocation, None)
    }

    #[cfg(test)]
    pub(crate) fn reserve_move_capacity_lease(
        self: &Arc<Self>,
        session_id: &str,
        input: &ContainerCapacityInput,
        allocation: mj_core::state::SessionResourceAllocation,
        source: Option<ContainerCapacityCommitment>,
    ) -> ContainerCapacityLease {
        self.joined_container_capacity_lease(session_id, input, &allocation, false)
            .unwrap()
            .unwrap_or_else(|| {
                self.reserve_container_capacity_with_source(
                    session_id, input, allocation, source, false,
                )
            })
    }

    /// Joining and retaining the reservation are one decision with its release.
    /// A different launch must not inherit a prior operation's admission.
    fn joined_container_capacity_lease(
        self: &Arc<Self>,
        session_id: &str,
        input: &ContainerCapacityInput,
        allocation: &mj_core::state::SessionResourceAllocation,
        hard_memory: bool,
    ) -> Result<Option<ContainerCapacityLease>> {
        let mut reservations = self
            .container_reservations
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let Some(reservation) = reservations.get_mut(session_id) else {
            return Ok(None);
        };
        if !same_target_group(&reservation.target_ids, &input.target_ids)
            || reservation.allocation != *allocation
            || reservation.hard_memory != hard_memory
        {
            return Err(anyhow::Error::new(Refusal::precondition(
                "another container launch with different sizing or a different target is already in progress; wait for it to finish and retry",
            )));
        }
        reservation.leases += 1;
        Ok(Some(ContainerCapacityLease {
            state: self.clone(),
            session_id: session_id.to_owned(),
        }))
    }

    fn reserve_container_capacity_with_source(
        self: &Arc<Self>,
        session_id: &str,
        input: &ContainerCapacityInput,
        allocation: mj_core::state::SessionResourceAllocation,
        source: Option<ContainerCapacityCommitment>,
        hard_memory: bool,
    ) -> ContainerCapacityLease {
        let mut reservations = self
            .container_reservations
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        match reservations.entry(session_id.to_owned()) {
            std::collections::btree_map::Entry::Vacant(entry) => {
                entry.insert(ContainerCapacityReservation {
                    leases: 1,
                    hard_memory,
                    target_ids: input.target_ids.clone(),
                    allocation,
                    source,
                });
            }
            std::collections::btree_map::Entry::Occupied(_) => {
                unreachable!("serialized launch admission already joined any existing reservation");
            }
        }
        drop(reservations);
        self.publish_revision();
        ContainerCapacityLease {
            state: self.clone(),
            session_id: session_id.to_owned(),
        }
    }

    /// One serialized decision for create, resume and Move. Create under a hard
    /// RAM limit retains the guard until registration; existing sessions
    /// install a lease before unlock.
    pub(crate) async fn validate_container_settings_size(
        &self,
        session_id: &str,
        allocation: Option<&mj_core::state::SessionResourceAllocation>,
    ) -> Result<()> {
        let Some(mj_core::state::SessionResourceAllocation::Container { cpus, memory_bytes }) =
            allocation
        else {
            return Ok(());
        };
        let target_id = self
            .session_record(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .target_template_id
            .clone();
        if let Some(input) = self.container_capacity_input(&target_id).await?
            && (*cpus > input.total.cpus || *memory_bytes > input.total.memory_bytes)
        {
            bail!("container resource allocation exceeds this host's reported CPU or memory limit");
        }
        Ok(())
    }

    /// RAM limit retains the guard until registration;
    /// install a lease before unlock.
    pub(crate) async fn admit_container_launch(
        self: &Arc<Self>,
        target_id: &str,
        allocation: Option<SessionResourceAllocation>,
        session_id: Option<&str>,
        replaced: BTreeSet<String>,
        source: Option<ContainerCapacityCommitment>,
    ) -> Result<ContainerAdmission<'_>> {
        let checked_target_id = target_id.to_owned();
        let (container, reason) = blocking(move || {
            let controller = Controller::load()?;
            let template = controller
                .config
                .targets
                .get(&checked_target_id)
                .with_context(|| format!("unknown target {checked_target_id:?}"))?;
            Ok((
                mj_core::config::is_container_target(template),
                container_memory_hard_limit_reason(template),
            ))
        })
        .await?;
        let empty = || ContainerAdmission {
            _guard: None,
            _lease: None,
            warning: None,
        };
        if !container {
            return Ok(empty());
        }
        let hard_memory = reason.is_some();
        let input = match self.container_capacity_input(target_id).await {
            Ok(Some(input)) => input,
            result if hard_memory => {
                return Err(match result {
                    Err(error) => error.context(Refusal::precondition(
                        "Mjolnir could not read this host's CPU and RAM capacity; check the target and retry")),
                    _ => anyhow::Error::new(Refusal::precondition(
                        "this target's host capacity is not ready yet; refresh the target and retry")
                        .with_code("container-capacity-unavailable")),
                });
            }
            Err(error) => {
                tracing::warn!(
                    target_id,
                    error = format!("{error:#}"),
                    "host capacity is unavailable; allowing container launch"
                );
                return Ok(empty());
            }
            Ok(None) => return Ok(empty()),
        };
        let Some(allocation @ SessionResourceAllocation::Container { .. }) = allocation else {
            return Err(anyhow::Error::new(Refusal::unusable(
                "container sessions require an explicit CPU and RAM allocation; choose a size before continuing")
                .with_code("container-size-required")));
        };
        let admission = self.container_admission.lock().await;
        if let Some(session_id) = session_id
            && let Some(lease) =
                self.joined_container_capacity_lease(session_id, &input, &allocation, hard_memory)?
        {
            return Ok(ContainerAdmission {
                _guard: None,
                _lease: Some(lease),
                warning: None,
            });
        }
        let admission_state = self.clone();
        let checked_input = input.clone();
        let capacity = blocking(move || {
            let (state, retired) = match mj_controller::database::committed_state()? {
                Some(committed) => (
                    committed.state.clone(),
                    committed.retired_container_allocations.clone(),
                ),
                None => (
                    mj_controller::database::load_state()?,
                    mj_controller::database::load_retired_container_allocations()?,
                ),
            };
            Ok(capacity_with_reservations_after(
                &checked_input,
                state.sessions.values(),
                &admission_state.container_capacity_reservations(),
                &replaced,
                &retired,
            ))
        })
        .await?;
        if let Some(reason) = reason
            && capacity.refuses(&allocation, true)
        {
            return Err(capacity_refusal(capacity, &allocation, reason));
        }
        let warning = capacity.overcommit_warning(&allocation);
        if let Some(warning) = &warning {
            tracing::warn!(target_id, session_id, "{warning}");
            if let Some(session_id) = session_id {
                self.push_notice(session_id, warning.clone());
            }
        }
        let (guard, lease) = match session_id {
            Some(session_id) => (
                None,
                Some(self.reserve_container_capacity_with_source(
                    session_id,
                    &input,
                    allocation,
                    source,
                    hard_memory,
                )),
            ),
            // Only a hard limit needs the check and the durable record to be one
            // decision; a warning may be computed concurrently, so batches of
            // other launches do not wait on each other's registration.
            None => (hard_memory.then_some(admission), None),
        };
        Ok(ContainerAdmission {
            _guard: guard,
            _lease: lease,
            warning,
        })
    }
}

fn capacity_refusal(
    capacity: mj_core::state::HostContainerCapacity,
    allocation: &mj_core::state::SessionResourceAllocation,
    reason: MemoryHardLimitReason,
) -> anyhow::Error {
    let code = if capacity.complete {
        "container-capacity-exceeded"
    } else {
        "container-capacity-unknown"
    };
    anyhow::Error::new(
        Refusal::unusable(capacity.refusal_message(allocation, reason.explanation()))
            .with_code(code),
    )
}

#[cfg(test)]
fn capacity_with_reservations<'a>(
    input: &ContainerCapacityInput,
    sessions: impl IntoIterator<Item = &'a SessionRecord>,
    reservations: &BTreeMap<String, ContainerCapacityReservation>,
) -> mj_core::state::HostContainerCapacity {
    capacity_with_reservations_after(
        input,
        sessions,
        reservations,
        &BTreeSet::new(),
        &RetiredContainerAllocations::new(),
    )
}

/// Capacity with reservations and sessions that are about to be replaced
/// removed from the durable counts.
fn capacity_with_reservations_after<'a>(
    input: &ContainerCapacityInput,
    sessions: impl IntoIterator<Item = &'a SessionRecord>,
    reservations: &BTreeMap<String, ContainerCapacityReservation>,
    additionally_replaced: &BTreeSet<String>,
    retired: &RetiredContainerAllocations,
) -> mj_core::state::HostContainerCapacity {
    let sessions = sessions.into_iter().collect::<Vec<_>>();
    let matching = reservations
        .iter()
        .filter(|(_, reservation)| reservation_affects_group(reservation, &input.target_ids))
        .collect::<Vec<_>>();
    let mut reserved_ids = matching
        .iter()
        .map(|(session_id, _)| session_id.as_str())
        .collect::<BTreeSet<_>>();
    reserved_ids.extend(additionally_replaced.iter().map(String::as_str));
    let mut capacity = mj_core::state::host_container_capacity(
        input.total,
        input.memory_is_pool,
        &input.target_ids,
        sessions
            .iter()
            .copied()
            .filter(|session| !reserved_ids.contains(session.id.as_str())),
        retired
            .values()
            .flatten()
            .map(|(target_id, allocation)| (target_id.as_str(), allocation.as_ref())),
    );
    let mut complete = capacity.complete;
    for (session_id, reservation) in matching {
        let destination_matches = same_target_group(&reservation.target_ids, &input.target_ids);
        let destination =
            destination_matches.then_some(container_commitment(&reservation.allocation));
        let source = reservation
            .source
            .as_ref()
            .filter(|source| {
                same_target_group(&source.target_ids, &input.target_ids)
                    && source_commitment_is_live(session_id, source, &sessions)
            })
            .map(|source| source.allocation.as_ref().and_then(container_commitment));
        match (source, destination) {
            (Some(Some(source)), Some(Some(destination))) => {
                // Until the source stop is durable both containers can own
                // host resources. Hold the larger allocation. Once the
                // durable record no longer owns that source allocation, only
                // the destination remains charged.
                add_container_commitment(
                    &mut capacity,
                    source.cpus.max(destination.cpus),
                    source.memory_bytes.max(destination.memory_bytes),
                );
            }
            (Some(Some(source)), None) => {
                add_container_commitment(&mut capacity, source.cpus, source.memory_bytes);
            }
            (Some(None), _) => complete = false,
            (None, Some(Some(destination))) => {
                add_container_commitment(&mut capacity, destination.cpus, destination.memory_bytes);
            }
            (Some(Some(_)), Some(None)) | (None, Some(None)) => {
                complete = false;
            }
            (None, None) => {}
        }
    }
    if !complete {
        let usable = mj_core::state::HostContainerSize {
            cpus: input.total.cpus.saturating_sub(capacity.reserved.cpus),
            memory_bytes: input
                .total
                .memory_bytes
                .saturating_sub(capacity.reserved.memory_bytes),
        };
        capacity.complete = false;
        capacity.committed = usable;
        capacity.remaining = mj_core::state::HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        };
    }
    capacity
}

fn source_commitment_is_live(
    session_id: &str,
    source: &ContainerCapacityCommitment,
    sessions: &[&SessionRecord],
) -> bool {
    sessions
        .iter()
        .find(|session| session.id == session_id)
        .is_some_and(|session| {
            source.target_ids.contains(&session.target_template_id)
                && mj_core::state::session_owns_container(session)
                && mj_core::state::counted_container_allocation(session)
                    == source.allocation.as_ref()
        })
}

fn container_commitment(
    allocation: &mj_core::state::SessionResourceAllocation,
) -> Option<mj_core::state::HostContainerSize> {
    match allocation {
        mj_core::state::SessionResourceAllocation::Container { cpus, memory_bytes } => {
            Some(mj_core::state::HostContainerSize {
                cpus: *cpus,
                memory_bytes: *memory_bytes,
            })
        }
        _ => None,
    }
}

fn add_container_commitment(
    capacity: &mut mj_core::state::HostContainerCapacity,
    cpus: u64,
    memory_bytes: u64,
) {
    capacity.committed.cpus = capacity.committed.cpus.saturating_add(cpus);
    capacity.committed.memory_bytes = capacity.committed.memory_bytes.saturating_add(memory_bytes);
    capacity.remaining.cpus = capacity.remaining.cpus.saturating_sub(cpus);
    capacity.remaining.memory_bytes = capacity.remaining.memory_bytes.saturating_sub(memory_bytes);
}

fn reservation_affects_group(
    reservation: &ContainerCapacityReservation,
    target_ids: &[String],
) -> bool {
    same_target_group(&reservation.target_ids, target_ids)
        || reservation
            .source
            .as_ref()
            .is_some_and(|source| same_target_group(&source.target_ids, target_ids))
}

fn same_target_group(left: &[String], right: &[String]) -> bool {
    left.len() == right.len() && left.iter().all(|target_id| right.contains(target_id))
}

/// Runtime history is the single publisher of capacity. Record differences
/// update only live owning containers; unrelated history edits and transcript
/// updates keep the same publication. Admission still checks its serialized
/// durable inputs before accepting a launch.
#[derive(Default)]
pub(super) struct ContainerCapacityProjection {
    records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    owners: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    hosts: Vec<(String, ContainerCapacityInput)>,
    retired: RetiredContainerAllocations,
    reservations: BTreeMap<String, ContainerCapacityReservation>,
    publication: mj_core::snapshot_map::SharedSnapshot<
        BTreeMap<String, mj_client::runtime_feed::RuntimeContainerCapacity>,
    >,
}

impl ContainerCapacityProjection {
    pub(super) fn project(
        &mut self,
        state: &RuntimeState,
        records: &mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
        retired: &RetiredContainerAllocations,
    ) -> mj_core::snapshot_map::SharedSnapshot<
        BTreeMap<String, mj_client::runtime_feed::RuntimeContainerCapacity>,
    > {
        let mut changed = false;
        for (id, record) in self.records.changes(records) {
            let owner = record.filter(|record| mj_core::state::session_owns_container(record));
            match (self.owners.get(id), owner) {
                (Some(before), Some(after))
                    if before.target_template_id == after.target_template_id
                        && mj_core::state::counted_container_allocation(before)
                            == mj_core::state::counted_container_allocation(after) => {}
                (_, Some(record)) => {
                    self.owners.insert(id.clone(), record.clone());
                    changed = true;
                }
                (Some(_), None) => {
                    self.owners.remove(id);
                    changed = true;
                }
                (None, None) => {}
            }
        }
        self.records = records.clone();
        let hosts = state
            .capacity_feed()
            .map(|feed| {
                let states = feed.states.borrow();
                feed.targets
                    .borrow()
                    .targets
                    .iter()
                    .filter(|target| {
                        target.kind == mj_controller::targets::DeploymentCapacityKind::Host
                    })
                    .filter_map(|target| {
                        let usage = states.get(&target.id)?.latest.usage.as_ref()?;
                        Some((
                            target.id.clone(),
                            ContainerCapacityInput {
                                target_ids: target.target_ids.clone(),
                                total: mj_core::state::HostContainerSize {
                                    cpus: usage.logical_cores,
                                    memory_bytes: usage.memory_total_bytes,
                                },
                                memory_is_pool: usage.memory_pool,
                            },
                        ))
                    })
                    .collect::<Vec<_>>()
            })
            .unwrap_or_default();
        let reservations = state.container_capacity_reservations();
        if changed
            || self.hosts != hosts
            || self.reservations != reservations
            || self.retired.changes(retired).next().is_some()
        {
            self.publication = hosts
                .iter()
                .map(|(id, input)| {
                    (
                        id.clone(),
                        mj_client::runtime_feed::RuntimeContainerCapacity {
                            target_ids: input.target_ids.clone(),
                            capacity: capacity_with_reservations_after(
                                input,
                                self.owners.values(),
                                &reservations,
                                &BTreeSet::new(),
                                retired,
                            ),
                        },
                    )
                })
                .collect::<BTreeMap<_, _>>()
                .into();
            self.hosts = hosts;
            self.retired = retired.clone();
            self.reservations = reservations;
        }
        self.publication.clone()
    }
}

pub(super) fn spawn_capacity_service(
    state: Arc<RuntimeState>,
    cancellation: CancellationToken,
) -> mj_core::runtime::JoinHandle<()> {
    let (targets_tx, storage_refresh, mut readings) =
        crate::pollers::spawn_daemon_capacity_poller();
    let (refresh, mut refresh_requests) = tokio::sync::watch::channel(0);
    mj_controller::target_storage::install_no_space_observer();
    mj_controller::target_storage::attach_refresh(storage_refresh);
    let initial = state
        .active_controller_projection()
        .deployment_capacity_targets();
    targets_tx.send_replace(CapacityProbeSet {
        targets: initial,
        refresh_generation: 0,
    });
    let (states_tx, states_rx) = tokio::sync::watch::channel(CapacityReadings::new());
    let feed = CapacityFeed {
        targets: targets_tx.subscribe(),
        states: states_rx,
        refresh,
    };
    if state.capacity.set(feed).is_err() {
        tracing::error!("the daemon capacity service was started twice");
    }
    mj_core::runtime::spawn(async move {
        let mut revisions = state.revisions();
        let mut storage = mj_controller::target_storage::subscribe();
        let mut full_hosts = BTreeSet::new();
        let mut storage_warning = None;
        let mut target_refresh_at = None;
        loop {
            let current_warning = targets_tx
                .borrow()
                .targets
                .iter()
                .find(|target| target.local)
                .and_then(|target| target.storage_warning.clone());
            if current_warning != storage_warning {
                if let Some(warning) = &current_warning {
                    state.push_notice("", warning.clone());
                }
                storage_warning = current_warning;
            }
            tokio::select! {
                _ = cancellation.cancelled() => break,
                changed = revisions.changed(), if target_refresh_at.is_none() => {
                    if changed.is_err() {
                        break;
                    }
                    target_refresh_at = Some(tokio::time::Instant::now() + TARGET_REFRESH_GAP);
                }
                _ = async {
                    if let Some(at) = target_refresh_at {
                        tokio::time::sleep_until(at).await;
                    }
                }, if target_refresh_at.is_some() => {
                    target_refresh_at = None;
                    revisions.borrow_and_update();
                    refresh_probe_targets(&state, &targets_tx, &states_tx, None);
                }
                changed = refresh_requests.changed() => {
                    if changed.is_err() {
                        break;
                    }
                    let generation = *refresh_requests.borrow_and_update();
                    refresh_probe_targets(&state, &targets_tx, &states_tx, Some(generation));
                }
                changed = storage.changed() => {
                    if changed.is_err() {
                        break;
                    }
                    storage.borrow_and_update();
                    announce_full_hosts(&state, &mut full_hosts);
                    state.publish_revision();
                }
                reading = readings.recv() => {
                    let Some(reading) = reading else {
                        tracing::error!("the daemon capacity poller stopped");
                        break;
                    };
                    // The service may have rebuilt the targets after the
                    // poller queued this result.
                    if !targets_tx.borrow().targets.iter().any(|current| current.same_schedule_identity(&reading.target)) {
                        continue;
                    }
                    states_tx.send_modify(|states| {
                        states
                            .entry(reading.target.id)
                            .or_default()
                            .apply(
                                reading.target.kind,
                                &reading.result,
                                reading.sampled_at_epoch_seconds,
                                reading.refresh_generation,
                            );
                        if let Ok(Some(usage)) = &reading.result {
                            mj_controller::target_storage::record_samples(
                                &usage.storage,
                                reading.sampled_at_epoch_seconds,
                            );
                        }
                    });
                    state.publish_revision();
                }
            }
        }
    })
}

/// Re-read probe inputs, including mbx's paths, before scheduling a refresh.
fn refresh_probe_targets(
    state: &RuntimeState,
    targets_tx: &tokio::sync::watch::Sender<CapacityProbeSet>,
    states_tx: &tokio::sync::watch::Sender<CapacityReadings>,
    refresh_generation: Option<u64>,
) {
    let targets = state
        .active_controller_projection()
        .deployment_capacity_targets();
    states_tx.send_if_modified(|states| {
        let before = states.len();
        states.retain(|id, _| targets.iter().any(|target| target.id == *id));
        states.len() != before
    });
    let mut publish = refresh_generation.is_some();
    targets_tx.send_if_modified(|current| {
        if refresh_generation.is_none() && current.targets == targets {
            return false;
        }
        publish |= !targets_match_schedule_identity(&current.targets, &targets);
        current.targets = targets;
        if let Some(generation) = refresh_generation {
            current.refresh_generation = generation;
        }
        true
    });
    if publish {
        state.publish_revision();
    }
}

fn targets_match_schedule_identity(
    left: &[mj_core::targets::DeploymentCapacityTarget],
    right: &[mj_core::targets::DeploymentCapacityTarget],
) -> bool {
    left.len() == right.len()
        && left
            .iter()
            .zip(right)
            .all(|(left, right)| left.same_schedule_identity(right))
}

/// Tell every surface once when a filesystem on a host becomes full.
fn announce_full_hosts(state: &RuntimeState, announced: &mut BTreeSet<String>) {
    let mut full = BTreeSet::new();
    for view in mj_controller::target_storage::views() {
        for filesystem in view.filesystems.iter().filter(|filesystem| {
            filesystem.condition == mj_core::targets::storage::StorageCondition::Full
        }) {
            let key = format!("{}\n{}", view.host, filesystem.space.mount);
            if announced.insert(key.clone()) {
                state.push_notice(
                    "",
                    format!(
                        "Disk full: {}. Sessions that write there wait instead of retrying; free space to continue.",
                        view.explanation(filesystem)
                    ),
                );
            }
            full.insert(key);
        }
    }
    announced.retain(|key| full.contains(key));
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn capacity_history_aggregates_samples_and_expires_whole_minute_buckets() {
        let mut state = CapacityReading::default();
        let record = |state: &mut CapacityReading, at, cpu_percent, memory_used_bytes| {
            state.apply(
                DeploymentCapacityKind::Host,
                &Ok(Some(DeploymentCapacityUsage {
                    ec2_instance_type: None,
                    physical_memory: None,
                    memory_pool: false,
                    cpu_percent,
                    memory_used_bytes,
                    memory_total_bytes: 100,
                    logical_cores: 4,
                    disk_total_bytes: None,
                    storage: Vec::new(),
                })),
                at,
                0,
            );
        };
        record(&mut state, 15, Some(20), 10);
        assert_eq!(state.summary().unwrap().window_seconds, 1);
        record(&mut state, 45, None, 20);
        record(&mut state, 315, Some(50), 30);
        assert_eq!(
            state.summary().unwrap(),
            CapacityWindowSummary {
                window_seconds: 301,
                sample_count: 3,
                cpu_percent_avg: Some(35.0),
                cpu_percent_max: Some(50),
                memory_used_bytes_avg: 20,
                memory_used_bytes_max: 30,
            }
        );
        for minute in 6..=65 {
            record(&mut state, minute * 60, Some(10), 9);
        }
        assert_eq!(state.minutes.iter().flatten().count(), 60);
        assert_eq!(
            state.summary().unwrap(),
            CapacityWindowSummary {
                window_seconds: 3541,
                sample_count: 60,
                cpu_percent_avg: Some(10.0),
                cpu_percent_max: Some(10),
                memory_used_bytes_avg: 9,
                memory_used_bytes_max: 9,
            }
        );
        state.apply(
            DeploymentCapacityKind::Host,
            &Err("probe failed".into()),
            125 * 60,
            0,
        );
        assert!(state.summary().is_none());
        assert_eq!(state.latest.usage.unwrap().cpu_percent, Some(10));
    }

    #[test]
    fn capacity_refusal_names_remaining_ram_and_never_promises_automatic_stop() {
        let capacity = mj_core::state::HostContainerCapacity {
            total: mj_core::state::HostContainerSize {
                cpus: 24,
                memory_bytes: 64 << 30,
            },
            reserved: mj_core::state::HostContainerSize {
                cpus: 0,
                memory_bytes: 12 << 30,
            },
            committed: mj_core::state::HostContainerSize {
                cpus: 20,
                memory_bytes: 44 << 30,
            },
            remaining: mj_core::state::HostContainerSize {
                cpus: 4,
                memory_bytes: (8 << 30) - 1,
            },
            complete: true,
        };
        let allocation = mj_core::state::SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: 16 << 30,
        };

        let error = capacity_refusal(capacity, &allocation, MemoryHardLimitReason::TargetSetting);
        let refusal = mj_core::refusal::Refusal::of(&error).expect("user-facing refusal");

        assert_eq!(refusal.code(), Some("container-capacity-exceeded"));
        assert!(refusal.message().contains("7.9 GiB left"));
        assert!(
            refusal
                .message()
                .contains("does not stop sessions automatically")
        );
    }

    // Hard-won: #1375: summed cgroup ceilings refused idle Podman hosts.
    // Hard-won: ea55df324: a queued Move reserved a conflicting launch before the owning Resume.
    #[tokio::test]
    async fn shared_admission_preserves_apple_ram_and_warns_for_cgroup_overcommit() {
        use mj_controller::controller::test_support::{IsolatedTest, test_name};
        use mj_core::state::SessionResourceAllocation;
        const NAME: &str = "shared_admission_preserves_apple_ram_and_warns_for_cgroup_overcommit";
        const CHILD: &str = "MJ_TEST_SHARED_CONTAINER_ADMISSION";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), NAME))
                .env(CHILD, "1")
                .env("MJ_INSTANCE", "shared-container-admission")
                .isolated_store(directory.path())
                .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut config = Config::default();
        let container = serde_json::from_value::<mj_core::config::ContainerTemplate>(
            serde_json::json!({"image": "unused-test-image"}),
        )
        .unwrap();
        config.targets.insert(
            "podman".into(),
            mj_core::config::TargetTemplate::LocalPodman {
                container: container.clone(),
            },
        );
        config.targets.insert(
            "apple".into(),
            mj_core::config::TargetTemplate::AppleContainer { container },
        );
        let hard_limit = mj_core::config::ContainerTemplate {
            memory_hard_limit: Some(true),
            ..config.targets["podman"].container().unwrap().clone()
        };
        config.targets.insert(
            "strict-podman".into(),
            mj_core::config::TargetTemplate::LocalPodman {
                container: hard_limit.clone(),
            },
        );
        config.targets.insert(
            "strict-docker".into(),
            mj_core::config::TargetTemplate::LocalDocker {
                container: hard_limit,
            },
        );
        config.profiles.insert(
            "codex".into(),
            mj_core::config::HarnessProfile {
                legacy_subagents: None,
                ..mj_core::config::HarnessProfile::new(
                    mj_core::config::HarnessKind::Codex,
                    mj_core::config::DataLayout::current()
                        .root()
                        .join("unused-capacity-profile"),
                )
            },
        );
        config.save().unwrap();
        let state = crate::daemon::tests::test_runtime_state_loading_the_store();
        // Hard-won: 5e70f76a1: admission fixtures omitted the serving profile catalog.
        state.profile_catalog.get_or_init(|| {
            mj_controller::profile_catalog::ProfileCatalog::new(
                tokio_util::sync::CancellationToken::new(),
            )
        });
        let target_ids = ["podman", "apple", "strict-podman", "strict-docker"]
            .map(str::to_owned)
            .to_vec();
        let target = mj_controller::targets::DeploymentCapacityTarget {
            stable_identity: None,
            id: "local".into(),
            host: "local".into(),
            target_ids: target_ids.clone(),
            kind: mj_controller::targets::DeploymentCapacityKind::Host,
            local: true,
            probes: Vec::new(),
            local_storage_paths: Vec::new(),
            storage_warning: None,
            probe_error: None,
        };
        let usage = mj_controller::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: Some(0),
            memory_used_bytes: 0,
            memory_total_bytes: 40 << 30,
            logical_cores: 4,
            disk_total_bytes: None,
            storage: Vec::new(),
        };
        let (targets, _) = tokio::sync::watch::channel(CapacityProbeSet {
            targets: vec![target],
            refresh_generation: 0,
        });
        let (_states, states) = tokio::sync::watch::channel(BTreeMap::from([(
            "local".to_owned(),
            CapacityReading {
                latest: TargetCapacityState {
                    usage: Some(usage),
                    ..Default::default()
                },
                ..Default::default()
            },
        )]));
        let (refresh, _) = tokio::sync::watch::channel(0);
        assert!(
            state
                .capacity
                .set(CapacityFeed {
                    targets: targets.subscribe(),
                    states,
                    refresh,
                })
                .is_ok()
        );
        let allocation = |memory_gib: u64| SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: memory_gib << 30,
        };
        let initial = state
            .admit_container_launch("apple", Some(allocation(24)), None, BTreeSet::new(), None)
            .await
            .unwrap();
        assert!(
            state.container_admission.try_lock().is_err(),
            "create holds admission until registration"
        );
        let workspace = mj_controller::database::create_workspace("capacity").unwrap();
        let mut busy = crate::daemon::tests::runtime_test_session(
            "busy",
            &workspace.id,
            SessionState::Provisioning,
        );
        busy.target_template_id = "apple".into();
        busy.target = None;
        busy.resource_allocation = Some(allocation(24));
        mj_controller::database::save_session(&busy).unwrap();
        drop(initial);

        for (target, expected_reason) in [
            (
                "apple",
                "Apple containers do not give freed memory back to macOS",
            ),
            (
                "strict-podman",
                "this target is configured to enforce RAM limits",
            ),
            (
                "strict-docker",
                "this target is configured to enforce RAM limits",
            ),
        ] {
            for session_id in [None, Some("resume"), Some("move")] {
                let replaced = if session_id == Some("move") {
                    BTreeSet::from(["move".into()])
                } else {
                    BTreeSet::new()
                };
                let error = state
                    .admit_container_launch(
                        target,
                        Some(allocation(16)),
                        session_id,
                        replaced,
                        None,
                    )
                    .await
                    .err()
                    .expect("RAM overcommit must refuse create, resume and move");
                let refusal = Refusal::of(&error).unwrap();
                assert_eq!(refusal.code(), Some("container-capacity-exceeded"));
                assert!(refusal.message().contains(expected_reason));
                assert_eq!(refusal.message().contains("macOS"), target == "apple");
                assert!(!refusal.message().contains("Nitro"));
            }
        }
        // Drive the actual daemon entry points too, so a caller cannot silently
        // bypass the common admission function in a later refactor.
        let create = serde_json::from_value(serde_json::json!({
            "remember_launch_choices": false, "remember_container_size": false,
            "create_managed_worktree": false, "subagents": mj_core::subagent::SubagentPolicy::None,
            "no_project_memory": false, "no_github_events": false,
            "workspace_id": workspace.id, "profile_id": "codex", "bundle_id": "",
            "target_template_id": "apple", "title": "capacity refusal",
            "additional_mounts": [], "resource_allocation": allocation(16)
        }))
        .unwrap();
        let error = state
            .start_create_session(create)
            .await
            .expect_err("create must refuse Apple RAM overcommit");
        assert_eq!(
            Refusal::of(&error).unwrap().code(),
            Some("container-capacity-exceeded")
        );
        let mut stopped = busy.clone();
        stopped.id = "resumable".into();
        stopped.state = SessionState::Stopped;
        stopped.target_template_id = "podman".into();
        stopped.last_profile = "codex".into();
        stopped.resource_allocation = Some(allocation(16));
        mj_controller::database::save_session(&stopped).unwrap();
        state.owner().edit_sessions(|sessions| {
            sessions.insert(stopped.id.clone(), stopped.clone());
        });
        let error = state
            .resume_session(ResumeSessionRequest {
                session_id: stopped.id.clone(),
                workspace_id: workspace.id.clone(),
                profile_id: "codex".into(),
                target_template_id: "apple".into(),
                additional_mounts: None,
                resource_allocation: None,
                discard_queue: false,
                repository_preflight: None,
            })
            .await
            .unwrap_err();
        assert_eq!(
            Refusal::of(&error).unwrap().code(),
            Some("container-capacity-exceeded")
        );
        let move_request = serde_json::from_value(serde_json::json!({
            "preparation": {
                "selection": {"session_id": stopped.id, "target_template_id": "apple"},
                "source_profile_id": "codex", "source_target_template_id": "podman",
                "cross_harness": false, "active": false, "queued_commands": [],
                "fingerprint": "prepared", "operation_id": "capacity-move"
            },
            "queue": null, "acknowledge_interruption": true
        }))
        .unwrap();
        let error = state
            .move_session(move_request)
            .await
            .expect_err("move must refuse Apple RAM overcommit");
        assert_eq!(
            Refusal::of(&error).unwrap().code(),
            Some("container-capacity-exceeded")
        );

        // A later queued Move must not reserve capacity before the owning Resume.
        let reserve_now = Arc::new(tokio::sync::Notify::new());
        let finish = Arc::new(tokio::sync::Notify::new());
        let (admitted_tx, admitted_rx) = tokio::sync::oneshot::channel();
        let first = state
            .start_or_join_lifecycle(stopped.id.clone(), LifecycleKind::Resume, {
                let reserve_now = reserve_now.clone();
                let finish = finish.clone();
                let allocation = allocation(16);
                move |state, id, _, _session_admission| async move {
                    reserve_now.notified().await;
                    let admitted = state
                        .admit_container_launch(
                            "podman",
                            Some(allocation),
                            Some(&id),
                            BTreeSet::new(),
                            None,
                        )
                        .await;
                    admitted_tx
                        .send(
                            admitted
                                .as_ref()
                                .map(|_| ())
                                .map_err(|error| format!("{error:#}")),
                        )
                        .unwrap();
                    let _lease = admitted?.into_lease();
                    finish.notified().await;
                    Ok(DaemonLifecycleResult::Done)
                }
            })
            .await
            .unwrap();
        let control = LifecycleControl::default();
        let pending = mj_core::runtime::spawn({
            let state = state.clone();
            let control = control.clone();
            let request = serde_json::from_value(serde_json::json!({
                "preparation": {
                    "selection": {"session_id": stopped.id, "target_template_id": "apple", "resource_allocation": allocation(4)},
                    "source_profile_id": "codex", "source_target_template_id": "podman",
                    "cross_harness": false, "active": false, "queued_commands": [],
                    "fingerprint": "prepared", "operation_id": "queued-capacity-move"
                },
                "queue": null, "acknowledge_interruption": true
            })).unwrap();
            async move { state.start_move_session(request, control).await }
        });
        tokio::time::timeout(Duration::from_secs(5), async {
            while !state.owner().lifecycle_intents.contains_key(&stopped.id) {
                tokio::task::yield_now().await;
            }
        })
        .await
        .expect("Move queues before the owning Resume reserves capacity");
        reserve_now.notify_one();
        let capacity_result = admitted_rx.await.unwrap();
        // Always release the earlier lifecycle before asserting, so a failed
        // regression cannot leave its executor waiting during test teardown.
        control.request_cancel("cancel queued Move after the owning capacity decision");
        finish.notify_one();
        let queued_result = pending.await.unwrap();
        let first_result = RuntimeState::wait_lifecycle_result(first).await;
        capacity_result.expect("the later Move must not preempt the owner's capacity reservation");
        first_result.unwrap();
        assert!(
            queued_result.is_err(),
            "the cancelled queued Move does not run"
        );
        assert!(state.container_capacity_reservations().is_empty());

        let admitted = state
            .admit_container_launch(
                "podman",
                Some(allocation(16)),
                Some("podman-launch"),
                BTreeSet::new(),
                None,
            )
            .await
            .unwrap();
        let warning = admitted.warning.as_deref().unwrap();
        assert!(!warning.contains("CPU"));
        assert!(warning.contains("more RAM"));
        assert_eq!(
            state.notices.lock().unwrap().back().unwrap().notice.text,
            warning
        );
        let notice_count = state.notices.lock().unwrap().len();
        let joined = state
            .admit_container_launch(
                "podman",
                Some(allocation(16)),
                Some("podman-launch"),
                BTreeSet::new(),
                None,
            )
            .await
            .unwrap();
        assert_eq!(
            state.notices.lock().unwrap().len(),
            notice_count,
            "joining must not duplicate launch warnings"
        );
        // A soft-budget launch must never lend its admission to an Apple
        // request, even if both templates share the physical host.
        assert!(
            state
                .admit_container_launch(
                    "apple",
                    Some(allocation(16)),
                    Some("podman-launch"),
                    BTreeSet::new(),
                    None
                )
                .await
                .is_err()
        );
        assert!(
            state
                .admit_container_launch(
                    "podman",
                    Some(allocation(4)),
                    Some("podman-launch"),
                    BTreeSet::new(),
                    None
                )
                .await
                .is_err()
        );
        drop(admitted);
        assert!(
            state
                .container_capacity_reservations()
                .contains_key("podman-launch")
        );
        drop(joined);
        let admitted = state
            .admit_container_launch(
                "apple",
                Some(allocation(4)),
                Some("apple-cpu"),
                BTreeSet::new(),
                None,
            )
            .await
            .unwrap();
        assert_eq!(admitted.warning, None, "CPU overcommit does not warn");
        drop(admitted);

        // Missing owner sizing refuses strict targets and warns on the rest.
        busy.resource_allocation = None;
        mj_controller::database::save_session(&busy).unwrap();
        for target in ["apple", "strict-podman", "strict-docker"] {
            let error = state
                .admit_container_launch(target, Some(allocation(4)), None, BTreeSet::new(), None)
                .await
                .err()
                .expect("an incomplete budget must refuse strict targets");
            let refusal = Refusal::of(&error).unwrap();
            assert_eq!(refusal.code(), Some("container-capacity-unknown"));
            assert!(refusal.message().contains("no recorded RAM size"));
        }
        let admitted = state
            .admit_container_launch("podman", Some(allocation(4)), None, BTreeSet::new(), None)
            .await
            .unwrap();
        assert!(
            admitted
                .warning
                .as_deref()
                .unwrap()
                .contains("no recorded size")
        );
        drop(admitted);
        // No successful reading exists on this separate runtime.
        let unavailable = crate::daemon::tests::test_runtime_state();
        assert!(
            unavailable
                .admit_container_launch("apple", Some(allocation(4)), None, BTreeSet::new(), None)
                .await
                .is_err()
        );
        assert!(
            unavailable
                .admit_container_launch("podman", Some(allocation(4)), None, BTreeSet::new(), None)
                .await
                .is_ok()
        );
    }

    #[test]
    fn reservation_replaces_the_same_sessions_active_commitment() {
        let mut active =
            mj_controller::controller::test_support::checkpoint_test_session("reserved-session");
        active.state = mj_core::state::SessionState::Running;
        active.target_template_id = "podman".into();
        active.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
            container_id: "container".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        active.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 4 << 30,
        });
        let reservations = BTreeMap::from([(
            active.id.clone(),
            ContainerCapacityReservation {
                leases: 1,
                hard_memory: false,
                target_ids: vec!["podman".into()],
                allocation: mj_core::state::SessionResourceAllocation::Container {
                    cpus: 4,
                    memory_bytes: 8 << 30,
                },
                source: None,
            },
        )]);
        let input = ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec!["podman".into()],
            total: mj_core::state::HostContainerSize {
                cpus: 4,
                memory_bytes: 8 << 30,
            },
        };

        let capacity = capacity_with_reservations(&input, [&active], &reservations);

        assert_eq!(
            capacity.committed,
            mj_core::state::HostContainerSize {
                cpus: 4,
                memory_bytes: 8 << 30,
            }
        );
        assert!(capacity.refuses(&reservations[&active.id].allocation, true));
    }

    // Hard-won: d27eb9f56: a same-host Move released its running source too early.
    // Hard-won: 03034132f: the reservation then kept charging it after it stopped.
    #[test]
    fn same_host_move_tracks_the_source_until_its_durable_stop() {
        let mut source =
            mj_controller::controller::test_support::checkpoint_test_session("moving-session");
        source.state = mj_core::state::SessionState::Running;
        source.target_template_id = "podman".into();
        source.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
            container_id: "container".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        source.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 8,
            memory_bytes: 16 << 30,
        });
        let input = ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec!["podman".into()],
            total: mj_core::state::HostContainerSize {
                cpus: 10,
                memory_bytes: 40 << 30,
            },
        };
        let reservations = BTreeMap::from([(
            source.id.clone(),
            ContainerCapacityReservation {
                leases: 1,
                hard_memory: false,
                target_ids: vec!["podman".into()],
                allocation: mj_core::state::SessionResourceAllocation::Container {
                    cpus: 2,
                    memory_bytes: 4 << 30,
                },
                source: Some(ContainerCapacityCommitment {
                    target_ids: vec!["podman".into()],
                    allocation: source.resource_allocation.clone(),
                }),
            },
        )]);

        let capacity = capacity_with_reservations(&input, [&source], &reservations);

        assert_eq!(capacity.committed.cpus, 8);
        assert_eq!(capacity.remaining.cpus, 2);

        let mut stopped = source.clone();
        stopped.state = mj_core::state::SessionState::Stopped;
        let capacity = capacity_with_reservations(&input, [&stopped], &reservations);
        assert_eq!(capacity.committed.cpus, 2);
        assert_eq!(capacity.remaining.cpus, 8);

        let mut destination = source.clone();
        destination.state = mj_core::state::SessionState::Provisioning;
        destination.target = None;
        destination.resource_allocation =
            Some(mj_core::state::SessionResourceAllocation::Container {
                cpus: 2,
                memory_bytes: 4 << 30,
            });
        let capacity = capacity_with_reservations(&input, [&destination], &reservations);
        assert_eq!(capacity.committed.cpus, 2);
        assert_eq!(capacity.remaining.cpus, 8);
    }

    // Hard-won: d27eb9f56: a cross-host Move could release its source host early.
    #[test]
    fn cross_host_move_charges_each_deployment_host_once() {
        let mut source =
            mj_controller::controller::test_support::checkpoint_test_session("moving-session");
        source.state = mj_core::state::SessionState::Running;
        source.target_template_id = "podman".into();
        source.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
            container_id: "container".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        source.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 8,
            memory_bytes: 16 << 30,
        });
        let reservations = BTreeMap::from([(
            source.id.clone(),
            ContainerCapacityReservation {
                leases: 1,
                hard_memory: false,
                target_ids: vec!["docker".into()],
                allocation: mj_core::state::SessionResourceAllocation::Container {
                    cpus: 4,
                    memory_bytes: 8 << 30,
                },
                source: Some(ContainerCapacityCommitment {
                    target_ids: vec!["podman".into()],
                    allocation: source.resource_allocation.clone(),
                }),
            },
        )]);
        let input = |target_id: &str| ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec![target_id.into()],
            total: mj_core::state::HostContainerSize {
                cpus: 10,
                memory_bytes: 40 << 30,
            },
        };

        let source_capacity =
            capacity_with_reservations(&input("podman"), [&source], &reservations);
        let destination_capacity =
            capacity_with_reservations(&input("docker"), [&source], &reservations);

        assert_eq!(source_capacity.committed.cpus, 8);
        assert_eq!(destination_capacity.committed.cpus, 4);

        let mut stopped = source;
        stopped.state = mj_core::state::SessionState::Stopped;
        let retired_source =
            capacity_with_reservations(&input("podman"), [&stopped], &reservations);
        assert_eq!(retired_source.committed.cpus, 0);
    }

    // Hard-won: d27eb9f56: destination admission counted a same-host source twice.
    #[test]
    fn same_host_move_admission_does_not_double_count_the_source() {
        let mut source =
            mj_controller::controller::test_support::checkpoint_test_session("moving-session");
        source.state = mj_core::state::SessionState::Running;
        source.target_template_id = "podman".into();
        source.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
            container_id: "container".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        source.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 8,
            memory_bytes: 16 << 30,
        });
        let input = ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec!["podman".into()],
            total: mj_core::state::HostContainerSize {
                cpus: 10,
                memory_bytes: 40 << 30,
            },
        };
        let replaced = BTreeSet::from([source.id.clone()]);

        let capacity = capacity_with_reservations_after(
            &input,
            [&source],
            &BTreeMap::new(),
            &replaced,
            &RetiredContainerAllocations::new(),
        );

        assert!(!capacity.refuses(
            &mj_core::state::SessionResourceAllocation::Container {
                cpus: 9,
                memory_bytes: 18 << 30,
            },
            true
        ));
    }

    // Hard-won: d27eb9f56: a joined web Move lease deleted the owner's reservation.
    // Hard-won: #1375: the first holder could finish while a join still needed its reservation.
    #[tokio::test]
    async fn joined_lease_cannot_remove_the_owning_reservation() {
        let state = crate::daemon::tests::test_runtime_state();
        let input = ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec!["podman".into()],
            total: mj_core::state::HostContainerSize {
                cpus: 8,
                memory_bytes: 16 << 30,
            },
        };
        let allocation = mj_core::state::SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 4 << 30,
        };

        for owner_finishes_first in [false, true] {
            let owner = state.reserve_container_capacity("session", &input, allocation.clone());
            let joined = state.reserve_container_capacity("session", &input, allocation.clone());
            let (first, last) = if owner_finishes_first {
                (owner, joined)
            } else {
                (joined, owner)
            };
            drop(first);
            assert!(
                state
                    .container_capacity_reservations()
                    .contains_key("session")
            );
            drop(last);
            assert!(
                !state
                    .container_capacity_reservations()
                    .contains_key("session")
            );
        }
    }

    // Hard-won: d27eb9f56: the terminal feed omitted daemon-only reservations.
    // Hard-won: 8c88175f7: every update scanned historical sessions for each host.
    // Hard-won: 2d2476348: retained revisions duplicated unchanged host rows.
    #[tokio::test]
    async fn runtime_capacity_projection_includes_the_move_reservation() {
        const HOST: &str = "runtime-capacity-sharing";
        let state = crate::daemon::tests::test_runtime_state();
        let target = mj_controller::targets::DeploymentCapacityTarget {
            stable_identity: None,
            id: "local".into(),
            host: HOST.into(),
            target_ids: vec!["podman".into()],
            kind: mj_controller::targets::DeploymentCapacityKind::Host,
            local: true,
            probes: Vec::new(),
            local_storage_paths: Vec::new(),
            storage_warning: None,
            probe_error: None,
        };
        let usage = mj_controller::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: Some(20),
            memory_used_bytes: 8 << 30,
            memory_total_bytes: 40 << 30,
            logical_cores: 10,
            disk_total_bytes: None,
            storage: Vec::new(),
        };
        let (targets, _targets_rx) = tokio::sync::watch::channel(CapacityProbeSet {
            targets: vec![target],
            refresh_generation: 0,
        });
        let (latest, latest_rx) = tokio::sync::watch::channel(BTreeMap::from([(
            "local".to_owned(),
            CapacityReading {
                latest: TargetCapacityState {
                    usage: Some(usage),
                    ..Default::default()
                },
                ..Default::default()
            },
        )]));
        let (refresh, _) = tokio::sync::watch::channel(0);
        assert!(
            state
                .capacity
                .set(CapacityFeed {
                    targets: targets.subscribe(),
                    states: latest_rx,
                    refresh,
                })
                .is_ok()
        );
        // The same storage publication supplies the session warnings and the
        // host rows. Retained revisions should share unchanged host rows.
        let storage_sample =
            |free| mj_controller::target_storage::test_storage_sample(HOST, free, 30 << 30);
        mj_controller::target_storage::record_samples(&[storage_sample(20 << 30)], 100);
        let before = state.runtime_publication().unwrap().metadata;
        state.publish_revision();
        let unchanged = state.runtime_publication().unwrap().metadata;
        assert!(before.host_capacities.ptr_eq(&unchanged.host_capacities));
        assert_eq!(
            before.host_capacities[0].reading.filesystems[0].available_bytes,
            20 << 30
        );
        mj_controller::target_storage::record_samples(&[storage_sample(0)], 101);
        let changed = state.runtime_publication().unwrap().metadata;
        assert!(!before.host_capacities.ptr_eq(&changed.host_capacities));
        let storage = changed
            .storage
            .iter()
            .find(|view| view.host == HOST)
            .unwrap();
        let row = &changed.host_capacities[0].reading.filesystems[0];
        assert_eq!(row.available_bytes, 0);
        assert_eq!(row.condition, storage.filesystems[0].condition);
        assert_eq!(
            before.host_capacities[0].reading.filesystems[0].available_bytes,
            20 << 30
        );

        targets.send_modify(|inputs| inputs.refresh_generation = 1);
        let pending = state.runtime_publication().unwrap().metadata;
        assert!(pending.host_capacities[0].refreshing);
        latest.send_modify(|states| states.get_mut("local").unwrap().latest.answered_refresh = 1);
        let finished = state.runtime_publication().unwrap().metadata;
        assert!(!finished.host_capacities[0].refreshing);

        let input = ContainerCapacityInput {
            memory_is_pool: false,
            target_ids: vec!["podman".into()],
            total: mj_core::state::HostContainerSize {
                cpus: 10,
                memory_bytes: 40 << 30,
            },
        };
        let mut source =
            mj_controller::controller::test_support::checkpoint_test_session("moving-session");
        source.state = mj_core::state::SessionState::Running;
        source.target_template_id = "podman".into();
        source.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
            container_id: "container".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        source.resource_allocation = Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 8,
            memory_bytes: 16 << 30,
        });
        let mut sessions = mj_core::state::State::default();
        sessions.sessions.insert(source.id.clone(), source.clone());
        let lease = state.reserve_move_capacity_lease(
            &source.id,
            &input,
            mj_core::state::SessionResourceAllocation::Container {
                cpus: 9,
                memory_bytes: 18 << 30,
            },
            Some(ContainerCapacityCommitment {
                target_ids: vec!["podman".into()],
                allocation: source.resource_allocation.clone(),
            }),
        );

        for index in 0..6_000 {
            let mut stopped = source.clone();
            stopped.id = format!("history-{index:06}");
            stopped.state = mj_core::state::SessionState::Stopped;
            sessions.sessions.insert(stopped.id.clone(), stopped);
        }
        let mut publisher = ContainerCapacityProjection::default();
        let retired = RetiredContainerAllocations::new();
        let projection = publisher.project(&state, &sessions.sessions, &retired);

        assert_eq!(
            projection["local"].capacity.committed,
            mj_core::state::HostContainerSize {
                cpus: 9,
                memory_bytes: 18 << 30,
            }
        );
        assert_eq!(projection["local"].capacity.remaining.cpus, 1);
        assert_eq!(publisher.owners.len(), 1);
        for index in 0..20 {
            sessions.sessions.get_mut("history-000001").unwrap().title = format!("history {index}");
            sessions.sessions.get_mut(&source.id).unwrap().title = format!("live {index}");
            assert!(projection.ptr_eq(&publisher.project(&state, &sessions.sessions, &retired)));
        }
        drop(lease);
        let released = publisher.project(&state, &sessions.sessions, &retired);
        assert_eq!(released["local"].capacity.committed.cpus, 8);
        assert_eq!(
            projection["local"].capacity.committed.cpus, 9,
            "held publication stays immutable"
        );
        sessions.sessions.get_mut(&source.id).unwrap().state =
            mj_core::state::SessionState::Stopped;
        let stopped = publisher.project(&state, &sessions.sessions, &retired);
        assert_eq!(stopped["local"].capacity.committed.cpus, 0);
        latest.send_modify(|readings| {
            readings
                .get_mut("local")
                .unwrap()
                .latest
                .usage
                .as_mut()
                .unwrap()
                .logical_cores = 12
        });
        let resized = publisher.project(&state, &sessions.sessions, &retired);
        assert_eq!(resized["local"].capacity.remaining.cpus, 12);
        targets.send_modify(|inputs| inputs.targets.clear());
        assert!(
            publisher
                .project(&state, &sessions.sessions, &retired)
                .is_empty()
        );
    }
    #[test]
    fn retired_harness_capacity_tracks_owned_containers_through_reclamation() {
        use mj_controller::database::{self, test_fixtures};
        use mj_controller::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::{HostContainerSize, TargetLocator};

        const CHILD: &str = "MJ_TEST_RETIRED_HARNESS_CAPACITY";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "retired_harness_capacity_tracks_owned_containers_through_reclamation",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "retired-harness-capacity")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let input = ContainerCapacityInput {
            target_ids: vec!["docker".into(), "podman".into()],
            total: HostContainerSize {
                cpus: 8,
                memory_bytes: 16 << 30,
            },
            memory_is_pool: true,
        };
        let capacity = || {
            let committed = database::committed_state().unwrap().unwrap();
            capacity_with_reservations_after(
                &input,
                committed.state.sessions.values(),
                &BTreeMap::new(),
                &BTreeSet::new(),
                &committed.retired_container_allocations,
            )
        };

        for (id, allocation) in [
            (
                "retired-sized",
                Some(SessionResourceAllocation::Container {
                    cpus: 2,
                    memory_bytes: 4 << 30,
                }),
            ),
            ("retired-unknown", None),
        ] {
            let mut session = test_fixtures::checkpoint_test_session(id);
            session.state = mj_core::state::SessionState::Stopped;
            session.target_template_id = "podman".into();
            session.resource_allocation = allocation;
            session.target = Some(Box::new(TargetLocator::LocalPodman {
                container_id: format!("mj-{id}"),
                workspace_storage: Default::default(),
                borrowed_from: None,
            }));
            database::save_session(&session).unwrap();
            test_fixtures::retire_test_harness(id).unwrap();

            let active = capacity();
            assert_eq!(active.complete, session.resource_allocation.is_some());
            if active.complete {
                assert_eq!(
                    active.committed,
                    HostContainerSize {
                        cpus: 2,
                        memory_bytes: 4 << 30
                    }
                );
            } else {
                assert_eq!(active.remaining.memory_bytes, 0);
            }
            let environment = database::session_environment(id).unwrap().unwrap();
            database::begin_environment_retirement(&environment.id).unwrap();
            assert_eq!(capacity(), active);
            database::finish_environment_retirement(&environment.id).unwrap();
            let reclaimed = capacity();
            assert!(reclaimed.complete);
            assert_eq!(reclaimed.remaining, input.total);
        }
    }
}
