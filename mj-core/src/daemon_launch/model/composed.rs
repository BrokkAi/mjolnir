//! Combined launch, waiter, daemon, and stop state. All process transitions
//! share this state; fault budgets are spent only when a fault is injected.

use super::*;

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum Client {
    ServiceReply,
    UnlinkAdmission,
    Preflight,
    ProbeFence,
    ProbeStoreHeld,
    ProbeFenceOnly,
    WaitPrior,
    Creating,
    Waiting,
    Ready,
    Failed,
    Killed,
}

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum Waiter {
    Absent,
    Starting,
    Running,
    Dead,
}

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum Daemon {
    Absent,
    Starting,
    AtFence,
    AtRecheck,
    Booting,
    Serving,
    ShuttingDown,
    Exiting,
    Dead,
}

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum Stop {
    NotStarted,
    Unlink,
    Probe,
    ProbeFence,
    ProbeStoreHeld,
    ProbeFenceOnly,
    Await,
    Ask,
    Request,
    Drain,
    Observe,
    Signal,
    Wait,
    Returned,
}

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum FenceOwner {
    Client,
    Stop,
    DeadClient,
    Daemon(usize),
}

#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
enum StopResult {
    Absent,
    Stopped,
    Unconfirmed,
    StillRunning,
}

#[derive(Clone, Debug, Eq, Hash, PartialEq)]
struct State {
    client: Client,
    current_launch: usize,
    cleanup_mask: u8,
    client_unlink_mask: u8,
    admission: [bool; 3],
    admission_file: [bool; 3],
    waiter_file: [bool; 3],
    service_pending: bool,
    manager_reachable: bool,
    latest_unknown: bool,
    waiter: [Waiter; 4],
    daemon: [Daemon; 4],
    admitted: [bool; 4],
    exit_code: [Option<i32>; 4],
    exit_recorded: [bool; 4],
    waiter_started_after_end: [bool; 4],
    waiter_started_before_stop_return: [bool; 4],
    waiter_launch: [usize; 4],
    store: Option<usize>,
    store_owner: Option<usize>,
    absent_owner: Option<usize>,
    fence_owner: Option<FenceOwner>,
    probe_store_held: bool,
    stop_store_held: bool,
    stop_unlink_mask: u8,
    dead_store_held: bool,
    startup_held: bool,
    dead_startup_held: bool,
    dead_admission_held: Option<usize>,
    first_launch_created: bool,
    stop: Stop,
    stop_launch: Option<usize>,
    stop_waited_launch: Option<usize>,
    stop_result: Option<StopResult>,
    absent_mask: u8,
    stop_launch_mask: u8,
    alive_when_reported: bool,
    waiter_lock: [Option<usize>; 3],
    waiting_on: [Option<usize>; 4],
    metadata: Option<(u8, usize)>,
    metadata_source: Option<usize>,
    stop_target: Option<usize>,
    stop_metadata: Option<(u8, usize)>,
    relied_fault: bool,
    hung_boot: Option<usize>,
    fault_boot_hang: bool,
    timed_out_while_pending: bool,
    sidecar: Option<(u8, usize)>,
    pid: [Option<u8>; 4],
    faults_open: bool,
    second_client_started: bool,
    reused_waiter_pid: Option<usize>,
    fault_pid_reuse: bool,
    fault_manager: bool,
    fault_client: bool,
    fault_waiter_before: bool,
    fault_waiter_after: bool,
    fault_daemon: bool,
}

// PID values matter only for equality. Renaming them in a fixed order keeps
// fresh and reused identities distinct without retaining arbitrary numbers.
fn normalize_pids(state: &mut State) {
    let mut names = [None; 7];
    let mut next = 0;
    let mut rename = |pid: &mut u8| {
        let entry = &mut names[*pid as usize];
        *pid = *entry.get_or_insert_with(|| {
            let assigned = next;
            next += 1;
            assigned
        });
    };
    for pid in state.pid.iter_mut().flatten() {
        rename(pid);
    }
    for (pid, _) in [
        &mut state.metadata,
        &mut state.sidecar,
        &mut state.stop_metadata,
    ]
    .into_iter()
    .flatten()
    {
        rename(pid);
    }
}

fn existing_launch_mask(state: &State) -> u8 {
    let mut mask = 0;
    for launch in 0..3 {
        if state.admission_file[launch] || state.waiter_file[launch] {
            mask |= 1 << launch;
        }
    }
    for i in 0..4 {
        if state.waiter[i] != Waiter::Absent {
            mask |= 1 << state.waiter_launch[i];
        }
    }
    if state.service_pending {
        mask |= 1;
    }
    mask
}

fn begin_launch(state: &mut State, launch: usize) {
    state.current_launch = launch;
    state.cleanup_mask = 0;
    for old in 0..3 {
        if state.admission_file[old] {
            state.cleanup_mask |= 1 << old;
        }
        if state.waiter_file[old] {
            state.cleanup_mask |= 1 << (old + 3);
        }
    }
    state.client = Client::Creating;
}

#[derive(Clone, Copy, Debug, PartialEq)]
enum Action {
    ServiceReply,
    ServiceStarts,
    ManagerRecovers,
    ManagerFails,
    ReuseWaiterPid(usize),
    QueryActive,
    QueryGone,
    EndFaultWindow,
    StartSecondClient,
    ClientUnlinkAdmission(usize),
    FinishClientUnlink,
    AcquireProbeFence,
    ProbeStore,
    ReleaseProbeStore,
    ReleaseProbeFence,
    ReleaseDeadStartup,
    ReleaseDeadAdmission,
    ReleaseDeadFence,
    ReleaseDeadStore,
    UsePrior,
    ObserveWaiterDead,
    WaiterStarts(usize),
    WakeWaiter(usize),
    Cleanup(usize),
    FinishLaunch,
    Spawn(usize, u8),
    AcquireDaemonFence(usize),
    AcquireStore(usize),
    Fence(usize),
    PublishSidecar(usize),
    Publish(usize),
    Ready,
    Deadline,
    WaiterExits(usize),
    KillClient,
    KillWaiter(usize),
    CrashDaemon(usize),
    HangBoot(usize),
    SelfShutdown(usize),
    ReleaseStore(usize),
    DaemonExits(usize),
    BeginStop,
    StopUnlink(usize),
    StopProceed,
    StopAcquireFence,
    StopProbeStore,
    StopReleaseStore,
    StopReleaseFence,
    StopWaitExpired,
    StopAbsent,
    AnswerStop,
    NoAnswerStop,
    GracefulAccepted,
    GracefulRejected,
    GracefulExit,
    ObserveExit,
    ObserveRunning,
    Signal,
    WaitForWaiter,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum Mutant {
    None,
    QueueFallback,
    ExitFallback,
    SharedWaiterLock,
    WaiterAdmission,
    NonAtomicFence,
    ClientUnlinksAfterProbe,
    NoStopFence,
    StopHung,
    Sidecar,
    SkipAbsentOwnerWaiter,
}

#[derive(Clone, Debug)]
struct Composed {
    mutant: Mutant,
    fault_mask: u8,
    manager_initially_reachable: bool,
    preflight_enabled: bool,
    outcome: ServiceOutcome,
    accepted: bool,
    accepted_pid_known: bool,
    ignores_signal: bool,
}

impl Composed {
    fn lock_index(&self, launch: usize) -> usize {
        if self.mutant == Mutant::SharedWaiterLock {
            0
        } else {
            launch
        }
    }
}

impl Model for Composed {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        let initial = State {
            client: Client::ServiceReply,
            current_launch: 0,
            cleanup_mask: 0,
            client_unlink_mask: 0,
            admission: [true, false, false],
            admission_file: [true, false, false],
            waiter_file: [true, false, false],
            service_pending: self.accepted,
            manager_reachable: self.manager_initially_reachable,
            latest_unknown: self.outcome == ServiceOutcome::Unknown,
            waiter: [Waiter::Absent; 4],
            daemon: [Daemon::Absent; 4],
            admitted: [false; 4],
            exit_code: [None; 4],
            exit_recorded: [false; 4],
            waiter_started_after_end: [false; 4],
            waiter_started_before_stop_return: [false; 4],
            waiter_launch: [0, 0, 0, 0],
            store: None,
            store_owner: None,
            absent_owner: None,
            fence_owner: None,
            probe_store_held: false,
            stop_store_held: false,
            stop_unlink_mask: 0,
            dead_store_held: false,
            startup_held: true,
            dead_startup_held: false,
            dead_admission_held: None,
            first_launch_created: true,
            stop: Stop::NotStarted,
            stop_launch: None,
            stop_waited_launch: None,
            stop_result: None,
            absent_mask: 0,
            stop_launch_mask: 0,
            alive_when_reported: false,
            waiter_lock: [None; 3],
            waiting_on: [None; 4],
            metadata: None,
            metadata_source: None,
            stop_target: None,
            stop_metadata: None,
            relied_fault: false,
            hung_boot: None,
            fault_boot_hang: false,
            timed_out_while_pending: false,
            sidecar: None,
            pid: [None; 4],
            faults_open: true,
            second_client_started: false,
            reused_waiter_pid: None,
            fault_pid_reuse: false,
            fault_manager: !self.manager_initially_reachable,
            fault_client: false,
            fault_waiter_before: false,
            fault_waiter_after: false,
            fault_daemon: false,
        };
        // Mutant checks start at the launch boundary; separate focused
        // cases cover the earlier preflight and predecessor interleavings.
        if self.mutant != Mutant::None {
            return vec![initial];
        }
        let mut preflight = initial.clone();
        preflight.client = Client::UnlinkAdmission;
        preflight.admission = [false; 3];
        preflight.admission_file = [false; 3];
        preflight.waiter_file = [false; 3];
        preflight.service_pending = false;
        preflight.first_launch_created = false;
        let mut states = vec![preflight.clone()];
        if self.outcome == ServiceOutcome::Rejected {
            // An earlier accepted unit may start after its client ended. The
            // next client can already be in preflight when that happens.
            let mut predecessor = preflight;
            predecessor.current_launch = 1;
            predecessor.admission_file[0] = true;
            predecessor.client_unlink_mask = 1;
            predecessor.waiter_file[0] = true;
            predecessor.waiter[0] = Waiter::Running;
            predecessor.waiter_lock[0] = Some(0);
            predecessor.daemon[0] = Daemon::Starting;
            predecessor.pid[0] = Some(0);
            predecessor.waiter_started_after_end[0] = true;
            predecessor.waiter_started_before_stop_return[0] = true;
            states.push(predecessor);
        }
        states.push(initial.clone());
        if self.outcome == ServiceOutcome::Unknown
            && self.manager_initially_reachable
            && self.accepted
        {
            // A reachable query can be indeterminate or report an active unit.
            let mut active = initial;
            active.latest_unknown = false;
            states.push(active);
        }
        states
    }

    fn actions(&self, state: &State, actions: &mut Vec<Action>) {
        // The environment may stop injecting faults at any point. Closing
        // this window does not spend any of the individual fault budgets.
        if state.faults_open {
            actions.push(Action::EndFaultWindow);
        }
        if state.client == Client::Killed
            && !state.second_client_started
            && !state.startup_held
            && matches!(state.stop, Stop::NotStarted | Stop::Returned)
        {
            actions.push(Action::StartSecondClient);
        }
        if state.client == Client::Waiting
            && (0..4).any(|i| {
                state.waiter[i] == Waiter::Dead
                    && state.waiter_launch[i] == state.current_launch
                    && (i != 0
                        || (self.outcome == ServiceOutcome::Accepted
                            && (self.accepted_pid_known || state.manager_reachable)))
                    && (state.reused_waiter_pid != Some(i) || (i == 0 && !self.accepted_pid_known))
                    && !(i == 1
                        && matches!(self.mutant, Mutant::QueueFallback | Mutant::ExitFallback)
                        && state.current_launch == 0)
            })
        {
            actions.push(Action::ObserveWaiterDead);
        }
        // An unrelated live process can reuse the PID of a dead waiter.
        // The index records which directly observed PID was reused.
        if state.faults_open
            && self.fault_mask & 32 != 0
            && !state.fault_pid_reuse
            && state.client == Client::Waiting
        {
            for i in 0..4 {
                if state.waiter[i] == Waiter::Dead
                    && state.waiter_launch[i] == state.current_launch
                    && (i != 0
                        || (self.outcome == ServiceOutcome::Accepted && self.accepted_pid_known))
                {
                    actions.push(Action::ReuseWaiterPid(i));
                }
            }
        }
        if state.client == Client::ServiceReply {
            actions.push(Action::ServiceReply);
        }
        if state.client == Client::UnlinkAdmission {
            if state.client_unlink_mask == 0 {
                actions.push(Action::FinishClientUnlink);
            }
            for launch in 0..3 {
                if state.client_unlink_mask & (1 << launch) != 0 {
                    actions.push(Action::ClientUnlinkAdmission(launch));
                }
            }
        }
        if state.dead_startup_held {
            actions.push(Action::ReleaseDeadStartup);
        }
        if state.dead_admission_held.is_some() {
            actions.push(Action::ReleaseDeadAdmission);
        }
        if state.fence_owner == Some(FenceOwner::DeadClient) {
            actions.push(Action::ReleaseDeadFence);
        }
        if state.dead_store_held {
            actions.push(Action::ReleaseDeadStore);
        }
        if (state.client == Client::Preflight
            || (state.client == Client::WaitPrior
                && state.store.is_none()
                && !state.dead_store_held))
            && state.fence_owner.is_none()
        {
            actions.push(Action::AcquireProbeFence);
        }
        if state.client == Client::ProbeFence {
            actions.push(Action::ProbeStore);
        }
        if state.client == Client::ProbeStoreHeld {
            actions.push(Action::ReleaseProbeStore);
        }
        if state.client == Client::ProbeFenceOnly {
            actions.push(Action::ReleaseProbeFence);
        }
        if state.client == Client::WaitPrior
            && state
                .metadata_source
                .is_some_and(|i| state.daemon[i] == Daemon::Serving)
        {
            actions.push(Action::UsePrior);
        }
        if state.client == Client::WaitPrior {
            actions.push(Action::Deadline);
        }
        if state.faults_open
            && self.fault_mask & 16 != 0
            && !state.fault_manager
            && state.manager_reachable
            && state.client == Client::Waiting
            && state.current_launch == 0
            && self.outcome != ServiceOutcome::Rejected
        {
            actions.push(Action::ManagerFails);
        }
        if !state.manager_reachable
            && !matches!(self.mutant, Mutant::QueueFallback | Mutant::ExitFallback)
            && state.client == Client::Waiting
            && state.current_launch == 0
        {
            actions.push(Action::ManagerRecovers);
        }
        if state.client == Client::Waiting
            && !matches!(self.mutant, Mutant::QueueFallback | Mutant::ExitFallback)
            && state.current_launch == 0
            && state.manager_reachable
            && !(self.outcome == ServiceOutcome::Accepted && self.accepted_pid_known)
            && matches!(
                self.outcome,
                ServiceOutcome::Accepted | ServiceOutcome::Unknown
            )
        {
            if !state.service_pending && matches!(state.waiter[0], Waiter::Absent | Waiter::Dead) {
                actions.push(Action::QueryGone);
            } else if state.latest_unknown {
                actions.push(Action::QueryActive);
            }
        }
        if state.service_pending {
            actions.push(Action::ServiceStarts);
        }
        if matches!(
            state.client,
            Client::ServiceReply
                | Client::UnlinkAdmission
                | Client::Preflight
                | Client::ProbeFence
                | Client::ProbeStoreHeld
                | Client::ProbeFenceOnly
                | Client::WaitPrior
                | Client::Creating
                | Client::Waiting
        ) && state.faults_open
            && !state.fault_client
            && self.fault_mask & 1 != 0
        {
            actions.push(Action::KillClient);
        }
        if state.client == Client::Creating {
            if state.cleanup_mask == 0 {
                actions.push(Action::FinishLaunch);
            }
            for entry in 0..6 {
                if state.cleanup_mask & (1 << entry) != 0 {
                    actions.push(Action::Cleanup(entry));
                }
            }
        }
        for i in 0..4 {
            let launch = state.waiter_launch[i];
            match state.waiter[i] {
                Waiter::Starting if state.waiting_on[i].is_none() => {
                    actions.push(Action::WaiterStarts(i))
                }
                Waiter::Starting if state.waiter_lock[self.lock_index(launch)].is_none() => {
                    actions.push(Action::WakeWaiter(i))
                }
                Waiter::Running if state.daemon[i] == Daemon::Absent => {
                    // Keep one fresh PID and every free PID still named by a
                    // file or stop snapshot. All other free PIDs are symmetric.
                    // At spawn there are at most three live daemons and three
                    // named PIDs, so seven values always include a fresh one.
                    let named = [state.metadata, state.sidecar, state.stop_metadata];
                    let mut fresh = false;
                    for pid in 0..7 {
                        if state.pid.iter().flatten().any(|used| *used == pid) {
                            continue;
                        }
                        let is_named = named.iter().flatten().any(|(old, _)| *old == pid);
                        if is_named || !fresh {
                            actions.push(Action::Spawn(i, pid));
                            if !is_named {
                                fresh = true;
                            }
                        }
                    }
                }
                Waiter::Running if state.daemon[i] == Daemon::Dead => {
                    actions.push(Action::WaiterExits(i))
                }
                _ => {}
            }
            if state.faults_open
                && matches!(state.waiter[i], Waiter::Starting | Waiter::Running)
                && ((state.daemon[i] == Daemon::Absent
                    && !state.fault_waiter_before
                    && self.fault_mask & 2 != 0)
                    || (state.daemon[i] != Daemon::Absent
                        && !state.fault_waiter_after
                        && self.fault_mask & 4 != 0))
            {
                actions.push(Action::KillWaiter(i));
            }
            match state.daemon[i] {
                Daemon::Starting
                    if state.fence_owner.is_none() || self.mutant == Mutant::NonAtomicFence =>
                {
                    actions.push(Action::AcquireDaemonFence(i))
                }
                Daemon::AtFence => actions.push(Action::AcquireStore(i)),
                Daemon::AtRecheck => actions.push(Action::Fence(i)),
                Daemon::Booting
                    if state.hung_boot != Some(i)
                        && state.sidecar != Some((state.pid[i].unwrap(), launch)) =>
                {
                    actions.push(Action::PublishSidecar(i))
                }
                Daemon::Booting
                    if state.hung_boot != Some(i)
                        && state.metadata != Some((state.pid[i].unwrap(), launch)) =>
                {
                    actions.push(Action::Publish(i))
                }
                _ => {}
            }
            if state.faults_open
                && self.fault_mask & 64 != 0
                && !state.fault_boot_hang
                && state.daemon[i] == Daemon::Booting
            {
                actions.push(Action::HangBoot(i));
            }
            if state.daemon[i] == Daemon::Serving
                && state.client == Client::Ready
                && state.stop == Stop::NotStarted
            {
                actions.push(Action::SelfShutdown(i));
            }
            if state.daemon[i] == Daemon::ShuttingDown {
                actions.push(Action::ReleaseStore(i));
            }
            if state.daemon[i] == Daemon::Exiting {
                actions.push(Action::DaemonExits(i));
            }
            if state.faults_open
                && matches!(
                    state.daemon[i],
                    Daemon::Booting | Daemon::Serving | Daemon::ShuttingDown | Daemon::Exiting
                )
                && !state.fault_daemon
                && self.fault_mask & 8 != 0
            {
                actions.push(Action::CrashDaemon(i));
            }
        }
        if state.client == Client::Waiting {
            if state.metadata.is_some_and(|(_, launch)| {
                state.daemon.iter().enumerate().any(|(i, daemon)| {
                    *daemon == Daemon::Serving && state.waiter_launch[i] == launch
                })
            }) {
                actions.push(Action::Ready);
            }
            // Production's readiness deadline bounds every readiness wait.
            // The focused fallback mutant cases choose the historical
            // ordering so the named defect, rather than a slow start, is hit.
            if self.mutant != Mutant::QueueFallback
                && (self.mutant != Mutant::ExitFallback
                    || (state.fault_waiter_before
                        && state.waiter[0] == Waiter::Dead
                        && state.waiter[1] == Waiter::Dead))
            {
                actions.push(Action::Deadline);
            }
        }
        if state.stop == Stop::NotStarted
            && !state.startup_held
            && matches!(
                state.client,
                Client::Ready | Client::Failed | Client::Killed
            )
            && (state.metadata.is_some() || self.mutant != Mutant::NoStopFence)
        {
            actions.push(Action::BeginStop);
        }
        if state.stop == Stop::NotStarted
            && !state.startup_held
            && matches!(
                state.client,
                Client::Ready | Client::Failed | Client::Killed
            )
            && state.metadata.is_none()
            && self.mutant == Mutant::NoStopFence
        {
            actions.push(Action::StopAbsent);
        }
        if state.stop == Stop::Await
            && state.metadata.is_none()
            && state.store.is_some_and(|i| state.hung_boot == Some(i))
        {
            actions.push(Action::StopWaitExpired);
        }
        match state.stop {
            Stop::Unlink => {
                if state.stop_unlink_mask == 0 {
                    actions.push(Action::StopProceed);
                }
                for launch in 0..3 {
                    if state.stop_unlink_mask & (1 << launch) != 0 {
                        actions.push(Action::StopUnlink(launch));
                    }
                }
            }
            Stop::Probe if state.fence_owner.is_none() => actions.push(Action::StopAcquireFence),
            Stop::ProbeFence => actions.push(Action::StopProbeStore),
            Stop::ProbeStoreHeld => actions.push(Action::StopReleaseStore),
            Stop::ProbeFenceOnly => actions.push(Action::StopReleaseFence),
            Stop::Await if state.metadata.is_some() => actions.push(Action::StopProceed),
            Stop::Await
                if state.store.is_none()
                    && !state.dead_store_held
                    && state.fence_owner.is_none() =>
            {
                actions.push(Action::StopAcquireFence)
            }
            Stop::Ask => {
                if state.store.is_some_and(|i| {
                    state.daemon[i] == Daemon::Serving
                        && state.stop_target == Some(i)
                        && state.metadata_source == state.stop_target
                        && state.stop_metadata
                            == Some((state.pid[i].unwrap(), state.waiter_launch[i]))
                }) {
                    actions.push(Action::AnswerStop);
                }
                actions.push(Action::NoAnswerStop);
            }
            Stop::Request => {
                if state
                    .stop_target
                    .is_some_and(|target| state.daemon[target] != Daemon::Dead)
                {
                    actions.push(Action::GracefulAccepted);
                }
                actions.push(Action::GracefulRejected);
            }
            Stop::Drain => {
                if state.stop_target.is_some_and(|target| {
                    matches!(state.daemon[target], Daemon::Booting | Daemon::Serving)
                }) {
                    actions.push(Action::GracefulExit);
                } else if state
                    .stop_target
                    .is_some_and(|target| state.daemon[target] == Daemon::Dead)
                {
                    actions.push(Action::ObserveExit);
                }
            }
            Stop::Observe => {
                if state
                    .stop_target
                    .is_some_and(|target| state.daemon[target] == Daemon::Dead)
                {
                    actions.push(Action::ObserveExit);
                } else {
                    actions.push(Action::ObserveRunning);
                }
            }
            Stop::Signal => actions.push(Action::Signal),
            Stop::Wait
                if state
                    .stop_launch
                    .is_some_and(|id| state.waiter_lock[self.lock_index(id)].is_none()) =>
            {
                actions.push(Action::WaitForWaiter)
            }
            _ => {}
        }
    }

    fn next_state(&self, state: &State, action: Action) -> Option<State> {
        let mut state = state.clone();
        match action {
            Action::EndFaultWindow => state.faults_open = false,
            Action::StartSecondClient => {
                state.relied_fault = false;
                state.timed_out_while_pending = false;
                state.second_client_started = true;
                state.startup_held = true;
                // A client first probes an already published daemon before it
                // starts another launch.
                if state
                    .metadata_source
                    .is_some_and(|i| state.daemon[i] == Daemon::Serving)
                {
                    assert_eq!(
                        launch_preflight(PreflightObservation::Ready),
                        PreflightDecision::UseReady
                    );
                    state.client = Client::Ready;
                    state.startup_held = false;
                } else if self.preflight_enabled {
                    state.client_unlink_mask = 0;
                    for launch in 0..3 {
                        if state.admission_file[launch] {
                            state.client_unlink_mask |= 1 << launch;
                        }
                    }
                    if self.mutant == Mutant::ClientUnlinksAfterProbe {
                        state.client_unlink_mask = 0;
                        state.client = Client::Preflight;
                    } else {
                        state.client = Client::UnlinkAdmission;
                    }
                } else {
                    begin_launch(&mut state, 2);
                }
            }
            Action::ClientUnlinkAdmission(launch) => {
                state.client_unlink_mask &= !(1 << launch);
                state.admission_file[launch] = false;
            }
            Action::FinishClientUnlink => state.client = Client::Preflight,
            Action::AcquireProbeFence => {
                state.fence_owner = Some(FenceOwner::Client);
                state.client = Client::ProbeFence;
            }
            Action::ProbeStore => {
                if state.store.is_some() || state.dead_store_held {
                    assert_eq!(
                        launch_preflight(PreflightObservation::StoreBusy),
                        PreflightDecision::Wait
                    );
                    state.fence_owner = None;
                    state.client = Client::WaitPrior;
                } else {
                    assert_eq!(
                        launch_preflight(PreflightObservation::StoreFree),
                        PreflightDecision::Launch
                    );
                    state.probe_store_held = true;
                    state.client = Client::ProbeStoreHeld;
                }
            }
            Action::ReleaseProbeStore => {
                state.probe_store_held = false;
                state.client = Client::ProbeFenceOnly;
            }
            Action::ReleaseProbeFence => {
                state.fence_owner = None;
                let launch = if state.second_client_started {
                    2
                } else {
                    state.current_launch
                };
                begin_launch(&mut state, launch);
            }
            Action::ReleaseDeadStartup => {
                state.dead_startup_held = false;
                state.startup_held = false;
            }
            Action::ReleaseDeadAdmission => {
                let launch = state.dead_admission_held.take().unwrap();
                state.admission[launch] = false;
            }
            Action::ReleaseDeadFence => state.fence_owner = None,
            Action::ReleaseDeadStore => state.dead_store_held = false,
            Action::UsePrior => {
                assert_eq!(
                    launch_preflight(PreflightObservation::Ready),
                    PreflightDecision::UseReady
                );
                state.client = Client::Ready;
                state.startup_held = false;
            }
            Action::ObserveWaiterDead => {
                assert_eq!(
                    launch_readiness(Readiness::WaiterExited),
                    ReadinessDecision::Failed
                );
                state.client = Client::Failed;
                state.startup_held = false;
                state.admission[state.current_launch] = false;
            }
            Action::ReuseWaiterPid(i) => {
                state.fault_pid_reuse = true;
                state.reused_waiter_pid = Some(i);
            }
            Action::ManagerRecovers => state.manager_reachable = true,
            Action::ManagerFails => {
                state.manager_reachable = false;
                state.latest_unknown = true;
                state.fault_manager = true;
            }
            Action::QueryActive => state.latest_unknown = false,
            Action::QueryGone => {
                state.admission[state.current_launch] = false;
                state.client = Client::Failed;
                state.startup_held = false;
            }
            Action::ServiceReply => {
                if self.outcome == ServiceOutcome::Unknown
                    && !self.manager_initially_reachable
                    && matches!(self.mutant, Mutant::QueueFallback | Mutant::ExitFallback)
                {
                    state.waiter[1] = Waiter::Starting;
                    state.waiter_launch[1] = 0;
                    state.waiter_started_before_stop_return[1] = state.stop != Stop::Returned;
                } else {
                    match launch_after_service(self.outcome) {
                        LaunchDecision::WaitForService => {}
                        LaunchDecision::StartDetached => {
                            state.waiter_started_before_stop_return[1] =
                                state.stop != Stop::Returned;
                            state.waiter[1] = Waiter::Starting;
                            state.waiter_launch[1] = state.current_launch;
                        }
                    }
                }
                state.client = Client::Waiting;
            }
            Action::ServiceStarts => {
                state.service_pending = false;
                state.waiter_started_after_end[0] = !state.admission[0];
                state.waiter_started_before_stop_return[0] = state.stop != Stop::Returned;
                state.waiter[0] = Waiter::Starting;
                state.waiter_launch[0] = 0;
            }
            Action::Cleanup(entry) => {
                state.cleanup_mask &= !(1 << entry);
                let launch = entry % 3;
                if entry < 3 {
                    state.admission_file[launch] = false;
                } else if state.waiter_lock[self.lock_index(launch)].is_none() {
                    state.waiter_file[launch] = false;
                }
            }
            Action::FinishLaunch => {
                let launch = state.current_launch;
                state.admission[launch] = true;
                state.admission_file[launch] = true;
                state.waiter_file[launch] = true;
                if !state.first_launch_created && !state.second_client_started {
                    state.first_launch_created = true;
                    state.service_pending = self.accepted;
                    state.client = Client::ServiceReply;
                } else {
                    let waiter = if launch == 2 { 2 } else { 1 };
                    state.waiter[waiter] = Waiter::Starting;
                    state.waiter_launch[waiter] = launch;
                    state.waiter_started_before_stop_return[waiter] = state.stop != Stop::Returned;
                    state.client = Client::Waiting;
                }
            }
            Action::WaiterStarts(i) => {
                let launch = state.waiter_launch[i];
                if !state.waiter_file[launch] {
                    assert_eq!(waiter_at_start(WaiterStart::Missing), WaiterDecision::Exit);
                    state.waiter[i] = Waiter::Dead;
                } else if let Some(owner) = state.waiter_lock[self.lock_index(launch)] {
                    if matches!(
                        self.mutant,
                        Mutant::QueueFallback | Mutant::SharedWaiterLock
                    ) {
                        state.waiting_on[i] = Some(state.waiter_launch[owner]);
                    } else {
                        assert_eq!(waiter_at_start(WaiterStart::Occupied), WaiterDecision::Exit);
                        state.waiter[i] = Waiter::Dead;
                    }
                } else if self.mutant == Mutant::WaiterAdmission && !state.admission[launch] {
                    state.waiter[i] = Waiter::Dead;
                } else {
                    assert_eq!(
                        waiter_at_start(WaiterStart::Acquired),
                        WaiterDecision::Spawn
                    );
                    state.waiter_lock[self.lock_index(launch)] = Some(i);
                    state.waiter[i] = Waiter::Running;
                }
            }
            Action::WakeWaiter(i) => state.waiting_on[i] = None,
            Action::Spawn(i, pid) => {
                state.pid[i] = Some(pid);
                state.daemon[i] = Daemon::Starting;
            }
            Action::AcquireDaemonFence(i) => {
                let launch = state.waiter_launch[i];
                if self.mutant == Mutant::NonAtomicFence {
                    state.daemon[i] = Daemon::AtFence;
                } else if self.mutant != Mutant::WaiterAdmission
                    && !(state.admission_file[launch] && state.admission[launch])
                {
                    assert_eq!(
                        daemon_at_fence(DaemonFence::LaunchEnded),
                        DaemonDecision::ExitSuperseded
                    );
                    state.daemon[i] = Daemon::Dead;
                    state.exit_code[i] = Some(76);
                    state.pid[i] = None;
                } else {
                    state.fence_owner = Some(FenceOwner::Daemon(i));
                    state.daemon[i] = Daemon::AtFence;
                }
            }
            Action::AcquireStore(i) => {
                if state.store.is_some()
                    || state.probe_store_held
                    || state.stop_store_held
                    || state.dead_store_held
                {
                    assert_eq!(
                        daemon_at_fence(DaemonFence::StoreBusy),
                        DaemonDecision::ExitStoreOwned
                    );
                    state.daemon[i] = Daemon::Dead;
                    state.exit_code[i] = Some(75);
                    state.pid[i] = None;
                    if state.fence_owner == Some(FenceOwner::Daemon(i)) {
                        state.fence_owner = None;
                    }
                } else {
                    state.store = Some(i);
                    state.daemon[i] = Daemon::AtRecheck;
                }
            }
            Action::Fence(i) => {
                let launch = state.waiter_launch[i];
                let admission = state.admission_file[launch] && state.admission[launch];
                let observation = if self.mutant == Mutant::WaiterAdmission || admission {
                    DaemonFence::Admitted
                } else {
                    DaemonFence::LaunchEnded
                };
                match daemon_at_fence(observation) {
                    DaemonDecision::Start => {
                        state.store_owner = Some(launch);
                        state.admitted[i] = admission;
                        state.daemon[i] = Daemon::Booting;
                    }
                    DaemonDecision::ExitSuperseded => {
                        state.daemon[i] = Daemon::Dead;
                        state.exit_code[i] = Some(76);
                        state.store = None;
                        state.pid[i] = None;
                    }
                    DaemonDecision::ExitStoreOwned => unreachable!(),
                }
                if state.fence_owner == Some(FenceOwner::Daemon(i)) {
                    state.fence_owner = None;
                }
            }
            Action::PublishSidecar(i) => {
                state.sidecar = Some((state.pid[i].unwrap(), state.waiter_launch[i]));
            }
            Action::Publish(i) => {
                let identity = (state.pid[i].unwrap(), state.waiter_launch[i]);
                state.metadata = Some(identity);
                state.metadata_source = Some(i);
                state.daemon[i] = Daemon::Serving;
            }
            Action::Ready => {
                assert_eq!(launch_readiness(Readiness::Ready), ReadinessDecision::Ready);
                state.client = Client::Ready;
                state.startup_held = false;
                state.admission[state.current_launch] = false;
            }
            Action::Deadline => {
                state.timed_out_while_pending = state.client == Client::WaitPrior
                    || (state.current_launch == 0 && state.service_pending)
                    || (0..4).any(|i| {
                        state.waiter_launch[i] == state.current_launch
                            && (matches!(state.waiter[i], Waiter::Starting | Waiter::Running)
                                || matches!(
                                    state.daemon[i],
                                    Daemon::Starting
                                        | Daemon::AtFence
                                        | Daemon::AtRecheck
                                        | Daemon::Booting
                                        | Daemon::Serving
                                        | Daemon::ShuttingDown
                                        | Daemon::Exiting
                                ))
                    });
                assert_eq!(
                    launch_readiness(Readiness::DeadlineExpired),
                    ReadinessDecision::Failed
                );
                state.client = Client::Failed;
                state.startup_held = false;
                state.admission[state.current_launch] = false;
            }
            Action::WaiterExits(i) => {
                state.exit_recorded[i] =
                    waiter_at_exit(state.exit_code[i]) == WaiterDecision::RecordExit;
                state.waiter[i] = Waiter::Dead;
                state.waiting_on[i] = None;
                let launch = state.waiter_launch[i];
                if state.waiter_lock[self.lock_index(launch)] == Some(i) {
                    state.waiter_lock[self.lock_index(launch)] = None;
                }
            }
            Action::KillClient => {
                state.fault_client = true;
                state.dead_startup_held = state.startup_held;
                if state.fence_owner == Some(FenceOwner::Client) {
                    state.fence_owner = Some(FenceOwner::DeadClient);
                }
                if state.probe_store_held {
                    state.probe_store_held = false;
                    state.dead_store_held = true;
                }
                state.client = Client::Killed;
                if state.admission[state.current_launch] {
                    state.dead_admission_held = Some(state.current_launch);
                }
            }
            Action::KillWaiter(i) => {
                if !(state.second_client_started && state.current_launch == 0)
                    && state.waiter_launch[i] == state.current_launch
                    && (i != 0
                        || self.outcome == ServiceOutcome::Accepted
                        || (self.outcome == ServiceOutcome::Unknown
                            && self.accepted
                            && !matches!(
                                self.mutant,
                                Mutant::QueueFallback | Mutant::ExitFallback
                            )))
                {
                    state.relied_fault = true;
                }
                if state.daemon[i] == Daemon::Absent {
                    state.fault_waiter_before = true;
                } else {
                    state.fault_waiter_after = true;
                }
                state.waiter[i] = Waiter::Dead;
                state.waiting_on[i] = None;
                let launch = state.waiter_launch[i];
                if state.waiter_lock[self.lock_index(launch)] == Some(i) {
                    state.waiter_lock[self.lock_index(launch)] = None;
                }
            }
            Action::SelfShutdown(i) => {
                if state.metadata_source == Some(i) {
                    state.metadata = None;
                    state.metadata_source = None;
                }
                state.daemon[i] = Daemon::ShuttingDown;
            }
            Action::ReleaseStore(i) => {
                if state.metadata_source == Some(i) {
                    state.metadata = None;
                    state.metadata_source = None;
                }
                if state.sidecar == Some((state.pid[i].unwrap(), state.waiter_launch[i])) {
                    state.sidecar = None;
                }
                if state.store == Some(i) {
                    state.store = None;
                }
                state.daemon[i] = Daemon::Exiting;
            }
            Action::DaemonExits(i) => {
                state.daemon[i] = Daemon::Dead;
                state.pid[i] = None;
            }
            Action::HangBoot(i) => {
                state.hung_boot = Some(i);
                state.fault_boot_hang = true;
                if !(state.second_client_started && state.current_launch == 0)
                    && state.waiter_launch[i] == state.current_launch
                    && (i != 0
                        || self.outcome == ServiceOutcome::Accepted
                        || (self.outcome == ServiceOutcome::Unknown
                            && self.accepted
                            && !matches!(
                                self.mutant,
                                Mutant::QueueFallback | Mutant::ExitFallback
                            )))
                {
                    state.relied_fault = true;
                }
            }
            Action::CrashDaemon(i) => {
                if !(state.second_client_started && state.current_launch == 0)
                    && state.waiter_launch[i] == state.current_launch
                    && (i != 0
                        || self.outcome == ServiceOutcome::Accepted
                        || (self.outcome == ServiceOutcome::Unknown
                            && self.accepted
                            && !matches!(
                                self.mutant,
                                Mutant::QueueFallback | Mutant::ExitFallback
                            )))
                {
                    state.relied_fault = true;
                }
                state.fault_daemon = true;
                if state.hung_boot == Some(i) {
                    state.hung_boot = None;
                }
                state.daemon[i] = Daemon::Dead;
                if state.store == Some(i) {
                    state.store = None;
                }
                state.exit_code[i] = None;
                state.pid[i] = None;
            }
            Action::StopWaitExpired => {
                let owner = state.store.expect("the timed-out store is held");
                assert_eq!(state.hung_boot, Some(owner));
                assert_eq!(
                    stop_after_probe(StopProbeObservation::StoreBusyTimedOut),
                    StopProbeDecision::ReportStillRunning
                );
                state.stop_target = Some(owner);
                state.alive_when_reported = true;
                state.stop_result = Some(StopResult::StillRunning);
                state.stop = Stop::Returned;
                state.startup_held = false;
            }
            Action::StopAbsent => {
                state.stop = Stop::Returned;
                state.stop_result = Some(StopResult::Absent);
                state.absent_mask = existing_launch_mask(&state);
            }
            Action::BeginStop => {
                state.startup_held = true;
                state.stop_launch_mask = existing_launch_mask(&state);
                state.stop_unlink_mask = 0;
                for launch in 0..3 {
                    if state.admission_file[launch] {
                        state.stop_unlink_mask |= 1 << launch;
                    }
                }
                state.stop = Stop::Unlink;
            }
            Action::StopUnlink(launch) => {
                state.stop_unlink_mask &= !(1 << launch);
                state.admission_file[launch] = false;
            }
            Action::StopProceed => {
                if state.metadata.is_some() {
                    assert_eq!(
                        stop_after_probe(StopProbeObservation::MetadataAvailable),
                        StopProbeDecision::ContactDaemon
                    );
                    state.stop_target = state.metadata_source;
                    state.stop_metadata = state.metadata;
                    state.stop = Stop::Ask;
                } else {
                    state.stop = Stop::Probe;
                }
            }
            Action::StopAcquireFence => {
                state.fence_owner = Some(FenceOwner::Stop);
                state.stop = Stop::ProbeFence;
            }
            Action::StopProbeStore => {
                if state.store.is_some() || state.dead_store_held || state.probe_store_held {
                    assert_eq!(
                        stop_after_probe(StopProbeObservation::StoreBusy),
                        StopProbeDecision::Wait
                    );
                    state.fence_owner = None;
                    state.stop = Stop::Await;
                } else {
                    state.stop_store_held = true;
                    state.stop = Stop::ProbeStoreHeld;
                }
            }
            Action::StopReleaseStore => {
                state.stop_store_held = false;
                state.stop = Stop::ProbeFenceOnly;
            }
            Action::StopReleaseFence => {
                state.fence_owner = None;
                state.absent_owner = state.store_owner;
                if let Some(id) = state
                    .store_owner
                    .filter(|_| self.mutant != Mutant::SkipAbsentOwnerWaiter)
                {
                    assert_eq!(
                        stop_after_probe(StopProbeObservation::StoreFreeWithOwner),
                        StopProbeDecision::WaitForWaiter
                    );
                    state.stop_launch = Some(id);
                    state.stop = Stop::Wait;
                } else {
                    assert_eq!(
                        stop_after_probe(StopProbeObservation::StoreFree),
                        StopProbeDecision::ReportAbsent
                    );
                    state.stop = Stop::Returned;
                    state.stop_result = Some(StopResult::Absent);
                    state.startup_held = false;
                    state.absent_mask = state.stop_launch_mask;
                }
            }
            Action::AnswerStop => {
                state.stop_launch = state.stop_metadata.map(|(_, launch)| launch);
                state.stop = Stop::Request;
            }
            Action::NoAnswerStop => {
                if self.mutant == Mutant::Sidecar {
                    state.stop_launch = state.sidecar.and_then(|(pid, launch)| {
                        (state
                            .stop_metadata
                            .is_some_and(|(old_pid, _)| old_pid == pid))
                        .then_some(launch)
                    });
                }
                state.stop = Stop::Signal;
            }
            Action::GracefulAccepted => {
                assert_eq!(
                    stop_after_request(StopRequest::Accepted),
                    StopRequestDecision::Drain
                );
                state.stop = Stop::Drain;
            }
            Action::GracefulRejected => {
                assert_eq!(
                    stop_after_request(StopRequest::FailedForce),
                    StopRequestDecision::Force
                );
                state.stop = Stop::Signal;
            }
            Action::GracefulExit => {
                if let Some(target) = state.stop_target {
                    state.daemon[target] = Daemon::ShuttingDown;
                    state.exit_code[target] = Some(0);
                }
            }
            Action::Signal => {
                if !self.ignores_signal
                    && let Some(i) = state.store
                    && state
                        .stop_metadata
                        .is_some_and(|(pid, _)| state.pid[i] == Some(pid))
                {
                    state.daemon[i] = Daemon::ShuttingDown;
                    state.exit_code[i] = Some(0);
                }
                state.stop = Stop::Observe;
            }
            Action::ObserveRunning => {
                if self.mutant == Mutant::StopHung && state.stop_launch.is_some() {
                    state.stop_waited_launch = state.stop_launch;
                    state.stop = Stop::Wait;
                } else {
                    assert_eq!(
                        stop_after_signal(StopObservation::StillRunning),
                        StopDecision::ReportStillRunning
                    );
                    state.alive_when_reported = true;
                    state.stop_result = Some(StopResult::StillRunning);
                    state.stop = Stop::Returned;
                    state.startup_held = false;
                }
            }
            Action::ObserveExit => {
                if let Some(launch) = state.stop_launch {
                    state.stop_waited_launch = Some(launch);
                    if state.waiter_lock[self.lock_index(launch)].is_some() {
                        assert_eq!(
                            stop_after_signal(StopObservation::ExitedWaiterAlive),
                            StopDecision::WaitForWaiter
                        );
                        state.stop = Stop::Wait;
                    } else {
                        assert_eq!(
                            stop_after_signal(StopObservation::ExitedWaiterGone),
                            StopDecision::ReportStopped
                        );
                        state.stop_result = Some(StopResult::Stopped);
                        state.stop = Stop::Returned;
                        state.startup_held = false;
                    }
                } else {
                    assert_eq!(
                        stop_after_signal(StopObservation::ExitedWithoutLaunch),
                        StopDecision::ReportStoppedUnconfirmed
                    );
                    state.stop_result = Some(StopResult::Unconfirmed);
                    state.stop = Stop::Returned;
                    state.startup_held = false;
                }
            }
            Action::WaitForWaiter => {
                state.stop_result = Some(if state.absent_owner.is_some() {
                    StopResult::Absent
                } else {
                    StopResult::Stopped
                });
                if state.absent_owner.is_some() {
                    state.absent_mask = state.stop_launch_mask;
                }
                state.stop = Stop::Returned;
                state.startup_held = false;
            }
        }
        // Once fault injection is closed these budgets cannot affect any
        // future transition. Keep the historical waiter fault only for the
        // focused non-queuing mutant witness.
        if !state.faults_open {
            state.fault_client = false;
            state.fault_manager = false;
            state.fault_pid_reuse = false;
            state.fault_waiter_after = false;
            state.fault_daemon = false;
            state.fault_boot_hang = false;
            if self.mutant != Mutant::ExitFallback {
                state.fault_waiter_before = false;
            }
        }
        // Only the first service launch queries the manager. Once the
        // client leaves that wait, these observations cannot affect a step.
        if state.current_launch != 0
            || matches!(
                state.client,
                Client::Ready | Client::Failed | Client::Killed
            )
        {
            state.manager_reachable = true;
            state.latest_unknown = false;
        }
        for i in 0..4 {
            if state.waiter[i] == Waiter::Dead {
                state.exit_code[i] = None;
                state.exit_recorded[i] = false;
                state.waiter_started_before_stop_return[i] = false;
            }
            if state.daemon[i] == Daemon::Dead {
                state.admitted[i] = false;
                if state.waiter[i] == Waiter::Dead {
                    state.waiter_started_after_end[i] = false;
                }
            }
        }
        normalize_pids(&mut state);
        Some(state)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::<Self>::always("no_late_server_after_absent_stop", |_, state| {
                (0..4).all(|i| {
                    state.absent_mask & (1 << state.waiter_launch[i]) == 0
                        || state.daemon[i] != Daemon::Serving
                })
            }),
            Property::<Self>::always("no_live_owner_waiter_after_absent_stop", |_, state| {
                state.stop_result != Some(StopResult::Absent)
                    || state
                        .absent_owner
                        .is_none_or(|id| state.waiter_lock[id].is_none())
            }),
            Property::<Self>::always("one_server", |_, state| {
                state
                    .daemon
                    .iter()
                    .filter(|d| **d == Daemon::Serving)
                    .count()
                    <= 1
            }),
            Property::<Self>::always("fence", |_, state| {
                (0..4).all(|i| state.daemon[i] != Daemon::Serving || state.admitted[i])
            }),
            Property::<Self>::always("late_waiters_harmless", |_, state| {
                (0..4).all(|i| {
                    !state.waiter_started_after_end[i] || state.daemon[i] != Daemon::Serving
                })
            }),
            Property::<Self>::always("launches_independent", |_, state| {
                (0..4).all(|i| {
                    state.waiting_on[i].is_none_or(|owner| owner == state.waiter_launch[i])
                })
            }),
            Property::<Self>::always("own_launch", |_, state| {
                state.stop_waited_launch.is_none()
                    || state
                        .stop_target
                        .is_some_and(|i| state.stop_waited_launch == Some(state.waiter_launch[i]))
            }),
            Property::<Self>::always("truthful_confirmed_stop", |_, state| {
                state.stop_result != Some(StopResult::Stopped)
                    || (state
                        .stop_target
                        .is_some_and(|target| state.daemon[target] == Daemon::Dead)
                        && state.stop_launch.is_some_and(|id| {
                            (0..4).all(|i| {
                                state.waiter_launch[i] != id
                                    || !state.waiter_started_before_stop_return[i]
                                    || !matches!(
                                        state.waiter[i],
                                        Waiter::Starting | Waiter::Running
                                    )
                            })
                        }))
            }),
            Property::<Self>::always("truthful_unconfirmed_stop", |_, state| {
                state.stop_result != Some(StopResult::Unconfirmed)
                    || (state.stop_launch.is_none()
                        && state
                            .stop_target
                            .is_some_and(|target| state.daemon[target] == Daemon::Dead))
            }),
            Property::<Self>::always("truthful_still_running", |_, state| {
                state.stop_result != Some(StopResult::StillRunning) || state.alive_when_reported
            }),
            Property::<Self>::always("launch_succeeds", |model, state| {
                !crate::model_check::is_terminal(model, state)
                    || state.client != Client::Failed
                    || state.relied_fault
                    || state.timed_out_while_pending
                    || (state.current_launch == 0
                        && model.outcome == ServiceOutcome::Unknown
                        && !model.accepted)
            }),
            Property::<Self>::always("everyone_settles", |model, state| {
                !crate::model_check::is_terminal(model, state)
                    || (matches!(
                        state.client,
                        Client::Ready | Client::Failed | Client::Killed
                    ) && matches!(state.stop, Stop::NotStarted | Stop::Returned)
                        && state.waiting_on.iter().all(Option::is_none))
            }),
        ]
    }
}

#[test]
fn daemon_launch_atomic_fence_still_allows_post_fence_kill_race() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 1,
        manager_initially_reachable: true,
        preflight_enabled: false,
        outcome: ServiceOutcome::Rejected,
        accepted: false,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::ServiceReply,
        Action::WaiterStarts(1),
        Action::Spawn(1, 0),
        Action::AcquireDaemonFence(1),
        Action::AcquireStore(1),
        Action::Fence(1),
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StartSecondClient,
        Action::Cleanup(0),
        Action::Cleanup(3),
        Action::FinishLaunch,
        Action::WaiterStarts(2),
        Action::Spawn(2, 1),
        Action::AcquireDaemonFence(2),
        Action::AcquireStore(2),
        Action::WaiterExits(2),
        Action::ObserveWaiterDead,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
        if action == Action::AcquireStore(2) {
            assert_eq!(state.exit_code[2], Some(75));
        }
    }
    assert_eq!(state.daemon[1], Daemon::Booting);
    assert_eq!(state.store, Some(1));
    assert_eq!(state.exit_code[2], None); // waiter observed the 75 exit
    assert_eq!(state.client, Client::Failed);
    assert!(!state.relied_fault);
    assert!(!state.timed_out_while_pending);
}

#[test]
fn daemon_launch_stop_waits_past_store_release() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 0,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Accepted,
        accepted: true,
        accepted_pid_known: true,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::EndFaultWindow,
        Action::ServiceReply,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
        Action::AcquireStore(0),
        Action::Fence(0),
        Action::PublishSidecar(0),
        Action::Publish(0),
        Action::Ready,
        Action::BeginStop,
        Action::StopUnlink(0),
        Action::StopProceed,
        Action::AnswerStop,
        Action::GracefulAccepted,
        Action::GracefulExit,
        Action::ReleaseStore(0),
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.store, None);
    assert_eq!(state.daemon[0], Daemon::Exiting);
    assert_eq!(state.stop, Stop::Drain);
    let mut enabled = Vec::new();
    model.actions(&state, &mut enabled);
    assert!(!enabled.contains(&Action::ObserveExit));
    for action in [
        Action::DaemonExits(0),
        Action::ObserveExit,
        Action::WaiterExits(0),
        Action::WaitForWaiter,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.stop_result, Some(StopResult::Stopped));
}

fn check_candidate(
    outcome: ServiceOutcome,
    accepted: bool,
    reachable: bool,
    pid_known: bool,
    ignores_signal: bool,
) {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 127,
        manager_initially_reachable: reachable,
        preflight_enabled: true,
        outcome,
        accepted,
        accepted_pid_known: pid_known,
        ignores_signal,
    };
    let start = std::time::Instant::now();
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().threads(1).spawn_bfs().join();
    eprintln!(
        "{outcome:?} accepted={accepted} reachable={reachable} pid_known={pid_known} ignores={ignores_signal}: {} states in {:?}",
        checker.unique_state_count(),
        start.elapsed()
    );
    for (property, path) in checker.discoveries() {
        eprintln!("{property}: {:?}", path.into_actions());
    }
    checker.assert_properties();
}

macro_rules! candidate {
    ($name:ident, $outcome:expr, $accepted:expr, $reachable:expr, $known:expr, $ignores:expr) => {
        #[test]
        fn $name() {
            check_candidate($outcome, $accepted, $reachable, $known, $ignores);
        }
    };
}

candidate!(
    daemon_launch_rejected,
    ServiceOutcome::Rejected,
    false,
    true,
    false,
    false
);
candidate!(
    daemon_launch_accepted_unknown_pid,
    ServiceOutcome::Accepted,
    true,
    true,
    false,
    false
);
candidate!(
    daemon_launch_accepted_known_pid,
    ServiceOutcome::Accepted,
    true,
    true,
    true,
    false
);
candidate!(
    daemon_launch_accepted_hung,
    ServiceOutcome::Accepted,
    true,
    true,
    false,
    true
);
candidate!(
    daemon_launch_unknown_unreachable_rejected,
    ServiceOutcome::Unknown,
    false,
    false,
    false,
    false
);
candidate!(
    daemon_launch_unknown_unreachable_accepted,
    ServiceOutcome::Unknown,
    true,
    false,
    false,
    false
);
candidate!(
    daemon_launch_unknown_unreachable_hung,
    ServiceOutcome::Unknown,
    true,
    false,
    false,
    true
);
candidate!(
    daemon_launch_unknown_reachable_rejected,
    ServiceOutcome::Unknown,
    false,
    true,
    false,
    false
);
candidate!(
    daemon_launch_unknown_reachable_accepted,
    ServiceOutcome::Unknown,
    true,
    true,
    false,
    false
);

#[test]
fn daemon_launch_historical_mutants_are_detected() {
    for (mutant, outcome, accepted, reachable, ignores_signal, fault_mask, property) in [
        (
            Mutant::SkipAbsentOwnerWaiter,
            ServiceOutcome::Accepted,
            true,
            true,
            false,
            0,
            "no_live_owner_waiter_after_absent_stop",
        ),
        (
            Mutant::QueueFallback,
            ServiceOutcome::Unknown,
            true,
            false,
            false,
            0,
            "truthful_confirmed_stop",
        ),
        (
            Mutant::ExitFallback,
            ServiceOutcome::Unknown,
            true,
            false,
            false,
            2,
            "launch_succeeds",
        ),
        (
            Mutant::SharedWaiterLock,
            ServiceOutcome::Accepted,
            true,
            true,
            false,
            1,
            "launches_independent",
        ),
        (
            Mutant::WaiterAdmission,
            ServiceOutcome::Unknown,
            true,
            false,
            false,
            1,
            "fence",
        ),
        (
            Mutant::StopHung,
            ServiceOutcome::Accepted,
            true,
            true,
            true,
            0,
            "everyone_settles",
        ),
        (
            Mutant::Sidecar,
            ServiceOutcome::Rejected,
            false,
            true,
            false,
            13,
            "own_launch",
        ),
        (
            Mutant::NonAtomicFence,
            ServiceOutcome::Rejected,
            false,
            true,
            false,
            1,
            "launch_succeeds",
        ),
        (
            Mutant::NoStopFence,
            ServiceOutcome::Unknown,
            true,
            false,
            false,
            1,
            "no_late_server_after_absent_stop",
        ),
        (
            Mutant::ClientUnlinksAfterProbe,
            ServiceOutcome::Unknown,
            true,
            false,
            false,
            1,
            "launch_succeeds",
        ),
    ] {
        let model = Composed {
            mutant,
            fault_mask,
            manager_initially_reachable: reachable,
            preflight_enabled: true,
            outcome,
            accepted,
            accepted_pid_known: true,
            ignores_signal,
        };
        let start = std::time::Instant::now();
        crate::model_check::assert_acyclic(&model);
        let checker = model.checker().threads(1).spawn_bfs().join();
        eprintln!(
            "{mutant:?}: {} states in {:?}: {:?}",
            checker.unique_state_count(),
            start.elapsed(),
            checker.assert_any_discovery(property).into_actions()
        );
    }
}

#[test]
fn daemon_launch_unknown_unaccepted_fails_visibly() {
    for reachable in [true, false] {
        let model = Composed {
            mutant: Mutant::None,
            fault_mask: 0,
            manager_initially_reachable: reachable,
            preflight_enabled: true,
            outcome: ServiceOutcome::Unknown,
            accepted: false,
            accepted_pid_known: false,
            ignores_signal: false,
        };
        let mut state = model.init_states().pop().unwrap();
        let actions = if reachable {
            [Action::ServiceReply, Action::QueryGone]
        } else {
            [Action::ServiceReply, Action::Deadline]
        };
        for action in actions {
            let mut enabled = Vec::new();
            model.actions(&state, &mut enabled);
            assert!(
                enabled.contains(&action),
                "{action:?} is not enabled in {state:?}"
            );
            state = model.next_state(&state, action).unwrap();
        }
        assert_eq!(state.client, Client::Failed);
    }
}

#[test]
fn daemon_launch_preflight_waits_for_readiness_or_store_release() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 9,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Rejected,
        accepted: false,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::ServiceReply,
        Action::WaiterStarts(1),
        Action::Spawn(1, 0),
        Action::AcquireDaemonFence(1),
        Action::AcquireStore(1),
        Action::Fence(1),
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StartSecondClient,
        Action::ClientUnlinkAdmission(0),
        Action::FinishClientUnlink,
        Action::AcquireProbeFence,
        Action::ProbeStore,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::WaitPrior);

    let mut ready = state.clone();
    for action in [
        Action::PublishSidecar(1),
        Action::Publish(1),
        Action::UsePrior,
    ] {
        let mut enabled = Vec::new();
        model.actions(&ready, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {ready:?}"
        );
        ready = model.next_state(&ready, action).unwrap();
    }
    assert_eq!(ready.client, Client::Ready);

    for action in [
        Action::CrashDaemon(1),
        Action::AcquireProbeFence,
        Action::ProbeStore,
        Action::ReleaseProbeStore,
        Action::ReleaseProbeFence,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::Creating);
}

#[test]
fn daemon_launch_late_accepted_unit_is_fenced_after_deadline() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 0,
        manager_initially_reachable: false,
        preflight_enabled: true,
        outcome: ServiceOutcome::Unknown,
        accepted: true,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::EndFaultWindow,
        Action::ServiceReply,
        Action::Deadline,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::Failed);
    assert_eq!(state.exit_code[0], Some(76));
    assert_eq!(state.store, None);
    assert_eq!(state.daemon[0], Daemon::Dead);
}

#[test]
fn daemon_launch_unknown_accepted_reaches_ready_with_manager_unreachable() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 0,
        manager_initially_reachable: false,
        preflight_enabled: true,
        outcome: ServiceOutcome::Unknown,
        accepted: true,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::EndFaultWindow,
        Action::ServiceReply,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
        Action::AcquireStore(0),
        Action::Fence(0),
        Action::PublishSidecar(0),
        Action::Publish(0),
        Action::Ready,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::Ready);
    assert_eq!(state.daemon[0], Daemon::Serving);
}

#[test]
fn daemon_launch_killed_preflight_releases_locks_in_any_order() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 1,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Rejected,
        accepted: false,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().remove(0);
    for action in [
        Action::FinishClientUnlink,
        Action::AcquireProbeFence,
        Action::ProbeStore,
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StartSecondClient,
        Action::FinishClientUnlink,
        Action::ReleaseDeadFence,
        Action::AcquireProbeFence,
        Action::ProbeStore,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::WaitPrior);
    assert!(state.dead_store_held);
    for action in [
        Action::ReleaseDeadStore,
        Action::AcquireProbeFence,
        Action::ProbeStore,
        Action::ReleaseProbeStore,
        Action::ReleaseProbeFence,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.client, Client::Creating);
}

#[test]
fn daemon_launch_rechecks_admission_after_client_is_killed() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 1,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Accepted,
        accepted: true,
        accepted_pid_known: true,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::ServiceReply,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StartSecondClient,
        Action::ClientUnlinkAdmission(0),
        Action::FinishClientUnlink,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    let mut enabled = Vec::new();
    model.actions(&state, &mut enabled);
    assert!(!enabled.contains(&Action::AcquireProbeFence));
    for action in [
        Action::AcquireStore(0),
        Action::ReleaseDeadAdmission,
        Action::Fence(0),
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.exit_code[0], Some(76));
    assert_eq!(state.store, None);
    assert_eq!(state.fence_owner, None);
}

#[test]
fn daemon_launch_expired_daemon_never_probes_dead_clients_store_lock() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 1,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Rejected,
        accepted: false,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().remove(1);
    for action in [
        Action::ClientUnlinkAdmission(0),
        Action::FinishClientUnlink,
        Action::AcquireProbeFence,
        Action::ProbeStore,
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StartSecondClient,
        Action::FinishClientUnlink,
        Action::ReleaseDeadFence,
        Action::AcquireDaemonFence(0),
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert!(state.dead_store_held);
    assert_eq!(state.store, None);
    assert_eq!(state.daemon[0], Daemon::Dead);
    assert_eq!(state.exit_code[0], Some(76));
}

#[test]
fn daemon_launch_can_serve_after_absent_stop_during_client_teardown() {
    let model = Composed {
        mutant: Mutant::NoStopFence,
        fault_mask: 1,
        manager_initially_reachable: false,
        preflight_enabled: true,
        outcome: ServiceOutcome::Unknown,
        accepted: true,
        accepted_pid_known: false,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::ServiceReply,
        Action::KillClient,
        Action::ReleaseDeadStartup,
        Action::StopAbsent,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
        Action::AcquireStore(0),
        Action::Fence(0),
        Action::ReleaseDeadAdmission,
        Action::PublishSidecar(0),
        Action::Publish(0),
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.stop_result, Some(StopResult::Absent));
    assert_eq!(state.daemon[0], Daemon::Serving);
    assert_ne!(state.absent_mask & 1, 0);
}

#[test]
fn daemon_launch_stop_reports_hung_boot_without_metadata() {
    let model = Composed {
        mutant: Mutant::None,
        fault_mask: 64,
        manager_initially_reachable: true,
        preflight_enabled: true,
        outcome: ServiceOutcome::Accepted,
        accepted: true,
        accepted_pid_known: true,
        ignores_signal: false,
    };
    let mut state = model.init_states().pop().unwrap();
    for action in [
        Action::ServiceReply,
        Action::ServiceStarts,
        Action::WaiterStarts(0),
        Action::Spawn(0, 0),
        Action::AcquireDaemonFence(0),
        Action::AcquireStore(0),
        Action::Fence(0),
        Action::HangBoot(0),
        Action::Deadline,
        Action::BeginStop,
        Action::StopUnlink(0),
        Action::StopProceed,
        Action::StopAcquireFence,
        Action::StopProbeStore,
        Action::StopWaitExpired,
    ] {
        let mut enabled = Vec::new();
        model.actions(&state, &mut enabled);
        assert!(
            enabled.contains(&action),
            "{action:?} is not enabled in {state:?}"
        );
        state = model.next_state(&state, action).unwrap();
    }
    assert_eq!(state.stop_result, Some(StopResult::StillRunning));
    assert_eq!(state.store, Some(0));
    assert_eq!(state.daemon[0], Daemon::Booting);
    assert_eq!(state.fence_owner, None);
}
