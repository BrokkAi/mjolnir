//! Bounded model of how a profile's login reaches its sessions, how a refusal
//! of it is judged, and who retries a turn that failed on it. It runs under
//! every ordering of renewals, daemon and worker crashes, lost replies,
//! refusals, background leases, Move fences, close, park and wake.
//!
//! Every decision that production makes with the pure functions of
//! `delivery_machine` is made here with the same functions: `login_step` after
//! each reply, `desired_login`, `locked_evidence` and `refusal_verdict` for a
//! failed turn's evidence, `retry_intent` and `retry_owner` for the worker's
//! retry, `hold_verdict` for a parent's wait on a child, and `target_admission`
//! for whether a sync may use a session. The conclusion of a reconciliation is
//! `RejectedLogins::sync_conclusion`, and the two install rules are
//! `install_outcome`. Mutants replace one decision with the defect a past fix
//! removed, by feeding the production function the facts the defect used.
//!
//! The durable facts are the profile's login (`canon`), what each worker holds
//! and its journal of the last failed turn. A daemon crash drops everything
//! volatile: the published reading, the pass, the registry (deliveries, views,
//! failures) and the in-flight requests. Workers survive it.
//!
//! Every request to a worker (`CredentialState`, `InstallCredentials`,
//! `ReadCredentials`) goes through one in-flight slot per worker connection:
//! the worker acts in one transition and its outcome, a success or a refusal,
//! then sits in flight until a reply step delivers it or a lost-reply step or a
//! crash drops it.
//!
//! Not modelled, and why: the renewal exchange itself (a renewal is an
//! environment input that holds the native login lock for a window and then
//! writes the new login: `refresh_machine`'s model owns its protocol, and a
//! spend whose result is lost ends in a sign-in-again state that no delivery
//! can fix); what a harness does with a replaced file (an assumption the
//! `claude_stripped_credentials.py` script pins); AWS, GitHub, skills and
//! slopcop steps of the same pass; the stalled-filesystem fixtures of G3-10;
//! the receipt harvest (`custody_machine`).
use super::*;
use crate::config::{HarnessKind, HarnessProfile};
use crate::credentials::{
    AuthenticationVerdict, CredentialSyncAction, CredentialSyncCause, CredentialSyncOutcome,
    CredentialSyncReason, CredentialSyncResult, InstallOutcome, InstallPolicy, LoginConclusion,
    LoginDeliveryState, LoginFailureVerdict, LoginFingerprint, RejectedLogins,
    credential_holds_refresh_token, install_outcome,
};
use stateright::{Checker, Model, Property};

const S: usize = 2;
/// Passes the periodic tick may start after the last renewal or daemon start.
const TICKS: u8 = 1;

/// A login the model tracks: the generation of its access token, and whether
/// it carries the refresh token. Generation 0 is no login.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Login {
    g: u8,
    refresh: bool,
}

type Snap = Option<Login>;

fn full(g: u8) -> Login {
    Login { g, refresh: true }
}

/// The token's name, without allocating: the model asks for it at every step.
fn tok_ref(g: u8) -> &'static str {
    const TOKENS: [&str; 8] = ["t0", "t1", "t2", "t3", "t4", "t5", "t6", "t7"];
    TOKENS[usize::from(g)]
}

/// The registry's identity of an access token, shared so a step allocates
/// nothing for it.
fn fingerprint_ref(g: u8) -> &'static LoginFingerprint {
    static FINGERPRINTS: std::sync::OnceLock<Vec<LoginFingerprint>> = std::sync::OnceLock::new();
    &FINGERPRINTS.get_or_init(|| {
        (0..8)
            .map(|g| LoginFingerprint::AccessToken(format!("t{g}")))
            .collect()
    })[usize::from(g)]
}

fn tok(g: u8) -> String {
    format!("t{g}")
}

fn gen_of(token: &str) -> u8 {
    token
        .strip_prefix('t')
        .and_then(|g| g.parse().ok())
        .expect("a model token")
}

type BytesCache = std::collections::HashMap<(bool, Login), std::rc::Rc<Vec<u8>>>;
type SnapshotCache = std::collections::HashMap<(bool, Snap), CredentialSnapshot>;

thread_local! {
    static BYTES: std::cell::RefCell<BytesCache> = Default::default();
    static SNAPSHOTS: std::cell::RefCell<SnapshotCache> = Default::default();
}

/// The bytes a harness of this kind stores for `login`. A copy without the
/// refresh token is what production's own stripping makes of the full one.
/// Memoised: the model asks for the same few logins at every step.
fn bytes(kind: HarnessKind, login: Login) -> std::rc::Rc<Vec<u8>> {
    BYTES.with(|cache| {
        cache
            .borrow_mut()
            .entry((kind == HarnessKind::Claude, login))
            .or_insert_with(|| std::rc::Rc::new(login_bytes(kind, login)))
            .clone()
    })
}

fn login_bytes(kind: HarnessKind, login: Login) -> Vec<u8> {
    let full_bytes = match kind {
        HarnessKind::Claude => serde_json::to_vec(&serde_json::json!({
            "claudeAiOauth": {
                "accessToken": format!("a{}", login.g),
                "refreshToken": format!("r{}", login.g),
                "expiresAt": i64::from(login.g) * 10_000,
            }
        })),
        _ => serde_json::to_vec(&serde_json::json!({
            "tokens": {
                "access_token": format!("a{}", login.g),
                "refresh_token": format!("r{}", login.g),
            },
            "last_refresh": chrono::DateTime::from_timestamp(i64::from(login.g) * 1000, 0)
                .expect("a timestamp")
                .to_rfc3339(),
        })),
    }
    .expect("a login serializes");
    if login.refresh {
        full_bytes
    } else {
        credential_copy_for_harness(kind, &full_bytes).into_owned()
    }
}

fn snapshot(kind: HarnessKind, snap: Snap) -> CredentialSnapshot {
    SNAPSHOTS.with(|cache| {
        cache
            .borrow_mut()
            .entry((kind == HarnessKind::Claude, snap))
            .or_insert_with(|| {
                snap.map_or_else(CredentialSnapshot::absent, |login| {
                    CredentialSnapshot::of(kind, &bytes(kind, login))
                })
            })
            .clone()
    })
}

type ReverseCache = std::collections::HashMap<(bool, String), Snap>;

thread_local! {
    static LOGINS: std::cell::RefCell<ReverseCache> = Default::default();
}

/// The login a snapshot is of, from what a worker's reply or `login_step`
/// returns. The model's logins are few, so each is tried.
fn login_of(kind: HarnessKind, snap: &CredentialSnapshot) -> Snap {
    if !snap.present {
        return None;
    }
    LOGINS.with(|cache| {
        cache
            .borrow_mut()
            .entry((kind == HarnessKind::Claude, snap.fingerprint.clone()))
            .or_insert_with(|| {
                (1..8)
                    .flat_map(|g| [true, false].map(|refresh| Login { g, refresh }))
                    .find(|login| snapshot(kind, Some(*login)) == *snap)
                    .map(Some)
                    .expect("a snapshot of a modelled login")
            })
            .to_owned()
    })
}

/// What a worker keeps of a login: the pushed copy, as `desired_login` makes it.
fn desired(kind: HarnessKind, canon: Snap) -> Snap {
    canon.map(|login| Login {
        g: login.g,
        refresh: !kind.copies_omit_refresh_token(),
    })
}

/// The access-token identity a login is judged by: Claude's token hash, the
/// whole file for others.
fn fp(kind: HarnessKind, snap: Snap) -> Option<u16> {
    snap.map(|login| {
        if kind == HarnessKind::Claude {
            u16::from(login.g) << 1
        } else {
            u16::from(login.g) << 1 | u16::from(login.refresh)
        }
    })
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    // G3: does each session hold the current login?
    /// c8d27f3c4, 93ec91caf: the admission ignores that a lifecycle owns the
    /// session.
    AdmissionIgnoresLifecycle,
    /// A lifecycle takes the session without waiting for a job that holds its
    /// connection (stated reason: the lease wait is the actor's, not a
    /// production decision).
    LifecycleSkipsConnectionWait,
    /// 545334b22, 93ec91caf: a delivery refused while the connection is busy
    /// is not woken when it frees.
    NoWakeOnRelease,
    /// 092de4e59: a worker woken from park stages the login it had.
    WakeKeepsStaleLogin,
    /// 403044ead: a push ends the delivery at once instead of waiting for the
    /// worker to report the login.
    ConcludeOnPush,
    /// b7e1ba88c: registering a delivery ignores a report that arrived first.
    RegistrationIgnoresView,
    /// c8d6236b7: a worker view that carries no login reads as "no
    /// publication".
    NoViewMeansNoPublication,
    /// `login_step` returns the session snapshot the loop already had, not the
    /// one it decided against.
    StaleRereadSession,
    /// `desired_login` stops stripping the refresh token from Claude's copy.
    DesiredKeepsRefreshToken,
    /// A step that failed (a refused install, a request that never reached the
    /// worker) leaves the delivery pending instead of ending it.
    FailedDeliveryStaysPending,
    /// A pass takes its targets from the channel, ahead of the publication the
    /// registry judges its registration against (round 3 of the review).
    PassReadsNewerPublication,
    /// An unreadable profile login replaces the delivery entry and with it the
    /// saved rejected install.
    UnreadableClearsMismatch,
    /// A new generation of the same target erases the rejection, as a
    /// registration that replaces the whole entry does.
    RegisterClearsRejection,
    /// The rejection is written only when the pass owns the delivery entry, at
    /// its generation: the status rule applied to the evidence.
    EvidenceNeedsGeneration,
    /// An unreadable login concludes only the pass's own entry: a session that
    /// left the list and came back keeps its old pending entry.
    UnreadableDoesNotRegister,
    /// A pass registers for a session it no longer holds when the registry has
    /// no entry for it.
    EmptyEntrySkipsTheRule,
    /// A pass changes a session's delivery entry whoever it belongs to.
    SettleUnconditionally,
    /// #1837: the new profile's pass is never queued for a session that moved
    /// to it (or skips it without settling), so the entry the old profile
    /// registered stays.
    SkipWithoutSettling,
    /// 7deb0633d: a publication under another profile does not count.
    OtherProfileViewIgnored,
    /// 3df2924ed: a pass delivers the reading it already has, not the newest
    /// stored login.
    PassReusesStaleReading,
    /// 3df2924ed, de1ab8d83: the failed session is delivered, and judged
    /// against, the reading its pass pinned, after another pass published a
    /// newer one.
    PinnedLoginDelivered,
    /// d8f21f06f: the worker installs what it is pushed, whatever it holds.
    WorkerInstallsUnconditionally,
    // G4: refused or only stale?
    /// 1b0779596: no reconciliation concludes a refusal.
    NoRefusalConcluded,
    /// 092de4e59: a delayed failure of an older token is judged against the
    /// token it already is, not the profile's current one.
    FailedTokenJudgedCurrent,
    /// fd3383852: an unlocked reading counts as evidence.
    UnlockedEvidenceAccepted,
    /// 57d3fe21b, 8fe7bb3d6, c7ea999a1: the verdict is judged against the last
    /// reading any pass took, when the result is taken in, not the pass's own.
    SharedEvidenceSlot,
    // G5: who retries?
    /// ca2b5bf8b: the worker decides the retry only when an install lands.
    RetryOnlyOnInstall,
    /// e552a4a27: any withdrawal ends the retry, even one before the prompt.
    WithdrawalBeforePromptBlocksRetry,
    /// 1d399ac64: a restart continuation counts as newer input.
    RestartCountsAsNewerInput,
    /// 052b22174: the submit gate ignores a steer that holds the queue.
    GateIgnoresSteerHold,
    /// e4639b18a: the daemon predicts the worker's retry.
    DaemonPredictsRetry,
    /// 34aa81bbf: the published intent is the submit gate's, not the durable
    /// intent.
    PublishIntentOnlyWhenGateOpen,
    /// 4dbd6d3d2: the held login and the retry intent are recorded from
    /// different publications.
    ViewFieldsRecordedSeparately,
    /// 13b15a094, 092de4e59: the retry the worker owes is not read from its
    /// view.
    RetryOwedIgnored,
}

/// Whose target list a session is in, as a publication of the targets says.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Member {
    /// This profile's.
    This,
    /// Another profile's, one that syncs no login file.
    Other,
    /// In no list.
    Neither,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Life {
    Live,
    Parked,
    /// Now under another profile, one that syncs no login file: nothing of
    /// this profile's pass reaches it, and the other profile's pass settles
    /// its delivery entry.
    Moved,
    Closed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Op {
    None,
    /// An in-place Move holds the staged credentials.
    Fence,
    Close,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Turn {
    Idle,
    Running(u8),
}

/// The worker's journal of its last failed turn.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Failed {
    token: u8,
    accepted: u8,
    terminal: u8,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Worker {
    life: Life,
    op: Op,
    alive: bool,
    /// Background work (a recovery copy, a review) holds the connection.
    leased: bool,
    held: Snap,
    turn: Turn,
    ordinal: u8,
    last_prompt: u8,
    failed: Option<Failed>,
    withdrawn: Option<u8>,
    /// An unconfirmed steer holds the queue.
    hold: bool,
    retried: u8,
    installed_since_failure: bool,
    /// The worker restarted since it last accepted a prompt.
    restarted: bool,
    /// The next install does not take.
    alter_next: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Reading {
    login: Snap,
    locked: bool,
    /// The failure whose pass took it.
    cause: Option<(u8, u8)>,
    /// The profile's login could not be read.
    error: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Trigger {
    Tick,
    Cause(u8),
    Wake(u8),
    Pulled,
    Renewed,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Outcome {
    token: Option<u8>,
    /// The reading the token was taken from.
    basis: Option<Reading>,
    unchanged: Option<Snap>,
    pushed: bool,
    pulled: bool,
    failed: bool,
    /// Another pass had published a newer login when the job started.
    superseded: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Pass {
    trigger: Trigger,
    pinned: Option<Reading>,
    cause_ordinal: u8,
    outcome: Option<Outcome>,
    /// The sessions the pass took from the published list when it started.
    targets: [bool; S],
    /// Each target's generation, as the publication the pass took it from
    /// says.
    stamps: [u8; S],
    /// The pass has read the login and registered its deliveries.
    registered: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum DState {
    Pending,
    Concluded { confirmed: bool },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Deliv {
    fp: u16,
    /// The profile whose pass registered it: 0 is this one, 1 the one the
    /// session moved to.
    owner: u8,
    /// The generation of the target the pass registered it for.
    stamp: u8,
    state: DState,
}

/// What a worker read back from a rejected install of a login: a fact about
/// that login and that target, kept apart from the delivery entry, so a new
/// generation of the same target does not erase it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Rejection {
    fp: u16,
    read_back: Snap,
    /// The target's value (it changes only when the session's target is
    /// retargeted in place), not its generation.
    value: u8,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct View {
    held: Option<u8>,
    intent: Option<u8>,
    through: u8,
    moved: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Concl {
    Refused(u8),
    Delivered { renewed: bool },
    Renewed,
    Unrefused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Failure {
    token: u8,
    ordinal: u8,
    concl: Option<Concl>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Next {
    State,
    Push,
    Pull,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum JPhase {
    Idle,
    Queued,
    /// The decision is made; the next request is to be sent.
    Ready(Next),
    /// A request is in flight.
    Waiting,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Job {
    phase: JPhase,
    /// The pass whose job this is.
    pass: u8,
    cur: Reading,
    sess: Snap,
    unchanged: bool,
    pulled: bool,
    req_fp: Option<u16>,
    evidence: Option<u8>,
    superseded: bool,
    /// How many times `login_step` sent the job round again.
    rereads: u8,
}

const IDLE_JOB: Job = Job {
    phase: JPhase::Idle,
    pass: 0,
    cur: Reading {
        login: None,
        locked: false,
        cause: None,
        error: false,
    },
    sess: None,
    unchanged: true,
    pulled: false,
    req_fp: None,
    evidence: None,
    superseded: false,
    rereads: 0,
};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Report {
    None,
    Deferred,
    Failed,
    Done,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Daemon {
    published: Option<Reading>,
    /// Passes of the profile that run at once: the coordinator spawns each
    /// queued pass as its own task.
    passes: [Option<Pass>; 2],
    /// Each session's target generation in the consumed publication, the one
    /// copy the registry judges every change against.
    stamp: [u8; S],
    /// The newest publication changed this session's target in place, rather
    /// than dropping the session from the list or adding it back.
    retargeted: [bool; S],
    /// The newest published generation: the channel, ahead of the consumed one
    /// while the coordinator has not yet consumed it.
    channel: [u8; S],
    /// Whose list each session is in, in the consumed publication and in the
    /// newest one, as the lifecycle left it when each was published.
    member: [Member; S],
    channel_member: [Member; S],
    /// A pass's job that waits for the session's previous job (the session's
    /// deliveries run one at a time).
    waiting: [Option<u8>; S],
    ticks: u8,
    owed: [bool; S],
    wake: [bool; S],
    pulled: bool,
    sync_now: bool,
    delivery: [Option<Deliv>; S],
    rejection: [Option<Rejection>; S],
    /// The generations at which a session's target took a new value (bit n is
    /// generation n); a target that left and came back keeps its value.
    valued: [u16; S],
    view: [Option<View>; S],
    failure: [Option<Failure>; S],
    pending_cause: [bool; S],
    jobs: [Job; S],
    reported: [Report; S],
    /// The registry's record of a refused profile login.
    refusal: Option<u8>,
    /// The last reading any pass took, for `SharedEvidenceSlot`.
    locked_slot: Option<Reading>,
    /// A finished pass's result, on its way to the registry.
    to_conclude: [Option<Pass>; S],
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Flight {
    next: Next,
    refused: bool,
    snap: Snap,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Budget {
    crash: u8,
    worker_crash: u8,
    lost: u8,
    refuse: u8,
    renew: u8,
    revoke: u8,
    turns: u8,
    withdraw: u8,
    configure: u8,
    hold: u8,
    leases: u8,
    ops: u8,
    moves: u8,
    parks: u8,
    refresh: u8,
    alter: u8,
    unreadable: u8,
    retarget: u8,
    /// Publications that leave a session out of the target list and put it back
    /// with the same target.
    flicker: u8,
    failures: u8,
}

impl Budget {
    /// The environment faults every scenario allows, and no other action. A
    /// scenario switches on what it needs and may raise a fault, never lower
    /// one: `init_states` refuses a model that does.
    fn faults() -> Self {
        Self {
            crash: 1,
            worker_crash: 1,
            lost: 1,
            refuse: 0,
            renew: 0,
            revoke: 0,
            turns: 0,
            withdraw: 0,
            configure: 0,
            hold: 0,
            leases: 0,
            ops: 0,
            moves: 0,
            parks: 0,
            refresh: 0,
            alter: 0,
            unreadable: 0,
            retarget: 0,
            flicker: 0,
            failures: 0,
        }
    }
}

/// What went wrong, and which replies were lost. Only the facts a property
/// cannot read from the state itself; a witness is a predicate on the state.
#[derive(Clone, Debug, PartialEq, Eq, Hash, Default)]
struct Events {
    /// One bit per request kind and outcome whose reply was lost.
    lost: u8,
    sent_while_unavailable: bool,
    regressed: bool,
    false_confirmation: bool,
    refused_without_evidence: bool,
    refused_a_replaced_login: bool,
    retried_into_busy: bool,
    stale_wake: bool,
    job_looped: bool,
    registered_for_a_departed_target: bool,
    repeated_rejected_install: bool,
    /// The login a worker rejected, as it read back, and the value of the
    /// session's target when it did, while the daemon that learned of it still
    /// runs.
    rejected: Option<(u16, Snap, u8)>,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    canon: Snap,
    valid_from: u8,
    renewing: bool,
    /// The profile's login cannot be read.
    unreadable: bool,
    daemon: Daemon,
    workers: [Worker; S],
    flights: [Option<Flight>; S],
    budget: Budget,
    ev: Events,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Action {
    /// A pass starts. The flag says the read took the native login lock.
    Start(Trigger, bool),
    /// A pass reads the login and registers its deliveries.
    Register(usize),
    /// The profile a session moved to registers a delivery for it.
    OtherPass(usize),
    JobStart(usize),
    /// The job sends its next request; the flag says the worker refuses it.
    Send(usize, bool),
    Deliver(usize),
    Lose(usize),
    Publish(usize),
    Accept(usize),
    /// The registry takes in a finished pass's result.
    Conclude(usize),
    TurnStart(usize),
    TurnEnd(usize),
    Retry(usize),
    Withdraw(usize),
    Configure(usize),
    HoldOn(usize),
    HoldOff(usize),
    WorkerRefresh(usize),
    /// The worker's next install does not take.
    AlterInstall(usize),
    /// The session's target changes within the profile (its configuration or
    /// route is published anew).
    Retarget(usize),
    /// A publication leaves the session out of the target list; the one that
    /// puts it back, with the same target, follows.
    ListLeave(usize),
    ListReturn(usize),
    /// The coordinator consumes the newest publication of a session's target.
    Consume(usize),
    /// The profile's login cannot be read, or can be again.
    LoginUnreadable,
    LoginReadable,
    LeaseBegin(usize),
    LeaseEnd(usize),
    OpBegin(usize, Op),
    OpEnd(usize, bool),
    Park(usize),
    Wake(usize),
    RenewBegin,
    RenewEnd,
    Revoke,
    WorkerCrash(usize),
    WorkerRecover(usize),
    DaemonCrash,
}

#[derive(Clone)]
struct Delivery {
    mutant: Mutant,
    kind: HarnessKind,
    sessions: usize,
    /// How many sessions the per-session faults and lifecycle actions may
    /// reach. The sessions of a scenario are identical, so a fault on the
    /// first stands for a fault on any; the daemon's own crash reaches all.
    faulty: usize,
    /// The per-session faults reach the second session only.
    faulty_second: bool,
    /// The oldest access token the provider still accepts at the start.
    valid_from: u8,
    /// Periodic passes after a renewal or a daemon start.
    ticks: u8,
    /// The coordinator consumes a publication after it appears: a pass can
    /// take its targets while the channel is ahead of the consumed copy.
    lagging: bool,
    /// How many passes of the profile may run at once.
    max_passes: usize,
    /// A pass takes its targets when it starts and registers its deliveries
    /// after reading the login: a separate step, in which the session can move.
    split_start: bool,
    /// The profile a session moves to registers a pending delivery for it.
    q_registers: bool,
    /// A renewal is already running at the start: the provider has rotated
    /// the token and the new login is not yet written.
    renewing: bool,
    /// The first session's turn already failed on token 1, which the daemon
    /// has not yet heard of.
    failed_at_start: bool,
    cancelled_at_start: bool,
    /// The profile's login at the start.
    canon: Snap,
    /// What each worker holds at the start.
    held: [Snap; S],
    budget: Budget,
}

type Scenario = fn(Mutant) -> Delivery;

impl Delivery {
    fn scenario(
        mutant: Mutant,
        kind: HarnessKind,
        sessions: usize,
        canon: Snap,
        held: [Snap; S],
        actions: impl FnOnce(&mut Budget),
    ) -> Self {
        let mut budget = Budget::faults();
        actions(&mut budget);
        Self {
            mutant,
            kind,
            sessions,
            faulty: sessions,
            faulty_second: false,
            valid_from: 1,
            lagging: false,
            max_passes: 1,
            ticks: TICKS,
            split_start: false,
            q_registers: false,
            renewing: false,
            failed_at_start: false,
            cancelled_at_start: false,
            canon,
            held,
            budget,
        }
    }

    fn mid_renewal(mut self) -> Self {
        self.renewing = true;
        self.valid_from = 2;
        self
    }

    fn failed_turn(mut self) -> Self {
        self.failed_at_start = true;
        self
    }

    /// The person cancelled after the failure, so the worker owes no retry.
    fn cancelled(mut self) -> Self {
        self.cancelled_at_start = true;
        self
    }

    fn split_registration(mut self) -> Self {
        self.split_start = true;
        self.q_registers = true;
        self
    }

    fn lagging_consume(mut self) -> Self {
        self.lagging = true;
        self
    }

    fn ticks(mut self, ticks: u8) -> Self {
        self.ticks = ticks;
        self
    }

    fn overlapping(mut self) -> Self {
        self.max_passes = 2;
        self
    }

    fn only_second_faulty(mut self) -> Self {
        self.faulty_second = true;
        self
    }

    fn fault_on(&self, i: usize) -> bool {
        if self.faulty_second {
            i == 1
        } else {
            i < self.faulty
        }
    }

    fn only_first_faulty(mut self) -> Self {
        self.faulty = 1;
        self
    }

    /// The profile already holds a renewed login the provider requires; the
    /// session still holds the old one.
    fn renewed(mut self) -> Self {
        self.canon = Some(full(2));
        self.valid_from = 2;
        self
    }

    fn stripped(g: u8) -> Snap {
        Some(Login { g, refresh: false })
    }

    /// A renewal reaches one session: push, lost replies, deferral behind a
    /// lease, wake on release, refusals, crashes of either side.
    fn renewal(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.renew = 1;
                b.leases = 1;
                b.refuse = 1;
            },
        )
    }

    /// Two passes of the profile run at once: the periodic pass is still
    /// delivering when a renewal's pass and a failure's pass start, so the
    /// published reading changes under a pass.
    fn overlap(mutant: Mutant) -> Self {
        let mut model = Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.renew = 1;
            },
        )
        .failed_turn()
        .cancelled()
        .overlapping();
        // The provider refuses the profile's current login.
        model.valid_from = 2;
        model
    }

    /// A session with a pending delivery is left out of the target list (a
    /// fence holds it), returns with the same target at a new generation, and a
    /// pass cannot read the profile's login.
    fn return_unreadable(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.ops = 1;
                b.unreadable = 1;
            },
        )
        .renewed()
    }

    /// A session moves to another profile while a pass of this one, which
    /// took the session as a target, is still reading the login. The other
    /// profile has registered its own delivery by the time the pass registers.
    fn stale_pass(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.ops = 1;
                b.moves = 1;
            },
        )
        .renewed()
        .split_registration()
    }

    /// A session moves to another profile, or is parked, while the coordinator
    /// has not yet consumed the publication that says so and a pass that took
    /// the session as a target registers: membership, profile and generation
    /// are the consumed publication's.
    fn lagging_membership(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.ops = 1;
                b.moves = 1;
                b.parks = 1;
            },
        )
        .renewed()
        .split_registration()
        .lagging_consume()
    }

    /// The worker's install does not take, and a pass cannot
    /// read the profile's login before the next one can.
    fn mismatch(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.alter = 1;
                b.unreadable = 1;
            },
        )
        .renewed()
        .ticks(3)
    }

    /// A session leaves the target list while the worker's install does not
    /// take, and returns with the same target at a new generation: what the
    /// worker read back is still the evidence, and the login is not sent again.
    fn returning_rejection(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.alter = 1;
                b.ops = 1;
            },
        )
        .renewed()
        .ticks(3)
    }

    /// A publication drops the session from the target list and puts it back
    /// unchanged while an install is in flight, so the returning pass registers
    /// its new generation before the old install's reply arrives, or the reply
    /// arrives while the session is out of the list.
    fn returning_in_flight(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.alter = 1;
                b.flicker = 1;
            },
        )
        .renewed()
        .split_registration()
        .ticks(2)
    }

    /// A session's target is published anew while the worker's install does not
    /// take and the coordinator has not yet consumed the publication: passes
    /// that start in the gap register and record against the consumed copy.
    fn lagging(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.alter = 1;
                b.retarget = 1;
            },
        )
        .renewed()
        .lagging_consume()
        .ticks(3)
    }

    /// A renewal fans out to two sessions that are reconciled concurrently,
    /// each on its own connection.
    fn fanout(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            2,
            Some(full(1)),
            [Self::stripped(1); S],
            |b| {
                b.renew = 1;
            },
        )
        .only_first_faulty()
    }

    /// The same, with the faults on the second session: the first is healthy
    /// and its delivery runs beside the second's failures.
    fn fanout_second(mutant: Mutant) -> Self {
        Self::fanout(mutant).only_second_faulty()
    }

    /// Lifecycle: a Move fence, close, park and wake around a renewal.
    fn lifecycle(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.renew = 1;
                b.ops = 1;
                b.moves = 1;
                b.parks = 1;
            },
        )
    }

    /// A turn fails on a renewed token: evidence, retry, and the parent's wait
    /// on its child.
    fn failure(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.turns = 1;
                b.hold = 1;
            },
        )
        .renewed()
    }

    /// The provider refuses the current login and two sessions fail on it.
    fn refusal(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            2,
            Some(full(1)),
            [Self::stripped(1); S],
            |b| {
                b.revoke = 1;
                b.turns = 1;
            },
        )
        .only_first_faulty()
    }

    /// A turn fails while a renewal holds the native lock: the pass cannot
    /// judge the failed token against a reading taken under it.
    fn evidence(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |_| {},
        )
        .mid_renewal()
        .failed_turn()
        .cancelled()
    }

    /// A session moves to another profile after its turn failed.
    fn profile_move(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.ops = 1;
                b.moves = 1;
            },
        )
        .renewed()
        .failed_turn()
        .cancelled()
    }

    /// The worker's journal decides whether it still owes a retry.
    fn withdrawal(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.turns = 1;
                b.withdraw = 1;
            },
        )
        .renewed()
    }

    /// A control command before the failed prompt does not withdraw its retry.
    fn configure(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Claude,
            1,
            Some(full(1)),
            [Self::stripped(1), None],
            |b| {
                b.turns = 1;
                b.configure = 1;
            },
        )
        .renewed()
    }

    /// A harness that keeps its refresh token refreshes in the session; the
    /// daemon pulls it back and fans it out.
    fn pull(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Codex,
            2,
            Some(full(1)),
            [Some(full(1)); S],
            |b| {
                b.refresh = 1;
            },
        )
        .only_first_faulty()
    }

    /// A harness refreshes in the session while the daemon pushes it a
    /// renewed login.
    fn race(mutant: Mutant) -> Self {
        Self::scenario(
            mutant,
            HarnessKind::Codex,
            1,
            Some(full(1)),
            [Some(full(1)), None],
            |b| {
                b.refresh = 1;
                b.renew = 1;
            },
        )
    }
}

fn sid(index: usize) -> String {
    format!("s{index}")
}

fn lost_bit(next: Next, refused: bool) -> u8 {
    let kind = match next {
        Next::State => 0,
        Next::Push => 1,
        Next::Pull => 2,
    };
    1 << (kind + if refused { 3 } else { 0 })
}

/// How a job ends.
#[derive(Clone, Debug)]
enum Finish {
    Failed,
    Done(LoginEnd),
}

impl Delivery {
    fn worker(held: Snap) -> Worker {
        Worker {
            life: Life::Live,
            op: Op::None,
            alive: true,
            leased: false,
            held,
            turn: Turn::Idle,
            ordinal: 0,
            last_prompt: 0,
            failed: None,
            withdrawn: None,
            hold: false,
            retried: 0,
            installed_since_failure: false,
            restarted: false,
            alter_next: false,
        }
    }

    /// What the worker's journal says it owes, as the worker decides it. With
    /// `faithful` unset, the mutant's input is fed instead.
    fn intent(&self, w: &Worker, faithful: bool) -> Option<(u8, u8)> {
        let token = w.failed.map(|failed| tok_ref(failed.token));
        let mutant = if faithful { Mutant::None } else { self.mutant };
        let completion = w.failed.map(|failed| CompletionFacts {
            terminal_ordinal: Some(u64::from(failed.terminal)),
            accepted_ordinal: if mutant == Mutant::WithdrawalBeforePromptBlocksRetry {
                0
            } else {
                u64::from(failed.accepted)
            },
            withdrawn_ordinal: w.withdrawn.map(u64::from),
            latest_prompt_accepted_ordinal: Some(
                if mutant == Mutant::RestartCountsAsNewerInput && w.restarted {
                    u64::from(w.last_prompt) + 1
                } else {
                    u64::from(w.last_prompt)
                },
            ),
            last_harness_turn_started_ordinal: None,
            auth_failure_token: token,
        });
        retry_intent(&IntentFacts {
            claude: self.kind == HarnessKind::Claude,
            withdrawn_by_state: false,
            completion,
        })
        .map(|(ordinal, token)| {
            (
                u8::try_from(ordinal).expect("a small ordinal"),
                gen_of(token),
            )
        })
    }

    fn gate_open(&self, w: &Worker, faithful: bool) -> bool {
        let mutant = if faithful { Mutant::None } else { self.mutant };
        w.turn == Turn::Idle && (!w.hold || mutant == Mutant::GateIgnoresSteerHold)
    }

    fn retry(&self, w: &Worker, faithful: bool) -> RetryDecision {
        let Some((ordinal, _)) = self.intent(w, faithful) else {
            return RetryDecision::NoIntent;
        };
        let token = w.failed.map_or("", |failed| tok_ref(failed.token));
        let held = tok_ref(w.held.map_or(0, |login| login.g));
        retry_owner(&RetryFacts {
            intent: Some((u64::from(ordinal), token)),
            expected: u64::from(ordinal),
            held,
            gate_open: self.gate_open(w, faithful),
        })
    }

    /// Whether the worker evaluates its retry now: it does after every event
    /// that can change the answer, except in the mutant that only looks when
    /// an install lands.
    fn retry_enabled(&self, w: &Worker) -> bool {
        w.alive
            && w.life == Life::Live
            && self.retry(w, false) == RetryDecision::Submit
            && (self.mutant != Mutant::RetryOnlyOnInstall || w.installed_since_failure)
    }

    /// What the worker publishes to the daemon.
    fn publication(&self, w: &Worker) -> View {
        let intent = self.intent(w, false).map(|(_, token)| token);
        View {
            held: w.held.map(|login| login.g),
            intent: if self.mutant == Mutant::PublishIntentOnlyWhenGateOpen
                && !self.gate_open(w, true)
            {
                None
            } else {
                intent
            },
            through: w.ordinal,
            moved: w.life == Life::Moved,
        }
    }

    /// Whether a periodic pass would do anything: a session holds less than
    /// the profile, a delivery is still pending, or a failure is unjudged. A
    /// pass over a settled profile changes nothing the model observes.
    fn needs_attention(&self, s: &State) -> bool {
        (0..self.sessions).any(|i| {
            let w = &s.workers[i];
            (w.alive
                && w.life == Life::Live
                && s.canon.is_some()
                && w.held != desired(self.kind, s.canon))
                || s.daemon.delivery[i].is_some_and(|delivery| delivery.state == DState::Pending)
                || s.daemon.failure[i].is_some_and(|failure| failure.concl.is_none())
                || (s.daemon.delivery[i].is_none() && w.alive && w.life == Life::Live)
        })
    }

    /// What the registry keeps when the worker publishes `view`.
    fn recorded(&self, old: Option<View>, mut view: View) -> View {
        if self.mutant == Mutant::ViewFieldsRecordedSeparately
            && let Some(old) = old
            && view.intent.is_none()
        {
            view.intent = old.intent;
        }
        view
    }

    fn publishes(&self, w: &Worker) -> bool {
        w.alive && matches!(w.life, Life::Live | Life::Moved)
    }

    /// The connection is not available to a sync: background work holds it,
    /// or the worker is not connected.
    fn busy(&self, w: &Worker) -> bool {
        w.leased || !w.alive
    }

    fn holds_connection(job: &Job) -> bool {
        matches!(job.phase, JPhase::Ready(_) | JPhase::Waiting)
    }

    /// `ProfileLogin::fingerprint` of a reading, for the registry.
    fn delivery_fp(&self, reading: &Reading) -> Option<u16> {
        fp(self.kind, reading.login)
    }

    fn mark_confirmed(&self, s: &mut State, i: usize) {
        let Some(delivery) = s.daemon.delivery[i] else {
            return;
        };
        let reported = s.daemon.view[i].and_then(|view| view.held).and_then(|g| {
            fp(
                self.kind,
                Some(Login {
                    g,
                    refresh: !self.kind.copies_omit_refresh_token(),
                }),
            )
        });
        if reported != Some(delivery.fp) {
            s.ev.false_confirmation = true;
        }
        s.daemon.delivery[i] = Some(Deliv {
            state: DState::Concluded { confirmed: true },
            ..delivery
        });
    }

    fn end_delivery(&self, s: &mut State, i: usize, requested: Option<u16>, pass_stamp: u8) {
        let now = s
            .daemon
            .published
            .and_then(|reading| self.delivery_fp(&reading));
        if requested.is_some()
            && now == requested
            && let Some(delivery) = s.daemon.delivery[i]
            && delivery.fp == requested.expect("checked")
            && self.entry_update(
                s,
                i,
                DeliveryChange::Conclude,
                Some((delivery.owner, delivery.stamp)),
                0,
                pass_stamp,
            ) == EntryUpdate::Replace
        {
            s.daemon.delivery[i] = Some(Deliv {
                state: DState::Concluded { confirmed: false },
                ..delivery
            });
        }
    }

    /// `RejectedLogins::start_delivery`, for the pass's reading.
    fn begin_delivery(&self, s: &mut State, i: usize, pass_stamp: u8) {
        let Some(reading) = s.daemon.published else {
            return;
        };
        if reading.error {
            // The pass could not read the login. It has registered (the caller
            // checked the rule): it records that on its own entry and keeps
            // what the entry saved (a rejected install), or, when the entry is
            // not its own (the session left and came back at a new
            // generation), replaces it with a concluded one. One mutant
            // replaces the entry always, as a settlement does; another never
            // replaces a stale one.
            if self.mutant == Mutant::UnreadableClearsMismatch {
                s.daemon.rejection[i] = None;
                s.daemon.delivery[i] = Some(Deliv {
                    fp: 0,
                    owner: 0,
                    stamp: pass_stamp,
                    state: DState::Concluded { confirmed: false },
                });
            } else if let Some(delivery) = s.daemon.delivery[i]
                && self.entry_update(
                    s,
                    i,
                    DeliveryChange::Conclude,
                    Some((delivery.owner, delivery.stamp)),
                    0,
                    pass_stamp,
                ) == EntryUpdate::Replace
            {
                s.daemon.delivery[i] = Some(Deliv {
                    state: DState::Concluded { confirmed: false },
                    ..delivery
                });
            } else if self.mutant != Mutant::UnreadableDoesNotRegister {
                s.daemon.delivery[i] = Some(Deliv {
                    fp: 0,
                    owner: 0,
                    stamp: pass_stamp,
                    state: DState::Concluded { confirmed: false },
                });
            }
            return;
        }
        let Some(fingerprint) = self.delivery_fp(&reading) else {
            return;
        };
        let held = s.daemon.view[i].and_then(|view| view.held);
        let confirmed = self.mutant != Mutant::RegistrationIgnoresView
            && held == reading.login.map(|login| login.g);
        // A login the worker rejected is not sent again while the worker's
        // copy is what it read back. The rejection is kept while the login and
        // the target's value are the ones it was recorded for, whatever the
        // generation, and goes when either changes or the worker holds the login.
        let value = self.value_at(s, i, pass_stamp);
        let kept = !confirmed
            && s.daemon.rejection[i]
                .is_some_and(|rejection| rejection.fp == fingerprint && rejection.value == value)
            && (self.mutant != Mutant::RegisterClearsRejection
                || s.daemon.delivery[i].is_none_or(|delivery| delivery.stamp == pass_stamp));
        if !kept {
            s.daemon.rejection[i] = None;
        }
        if kept
            && let Some(delivery) = s.daemon.delivery[i]
            && delivery.owner == 0
            && delivery.fp == fingerprint
        {
            // The entry follows the new generation and keeps its state.
            s.daemon.delivery[i] = Some(Deliv {
                stamp: pass_stamp,
                ..delivery
            });
            return;
        }
        s.daemon.delivery[i] = Some(Deliv {
            fp: fingerprint,
            owner: 0,
            stamp: pass_stamp,
            state: if confirmed {
                DState::Concluded { confirmed: true }
            } else {
                DState::Pending
            },
        });
    }

    /// The value of a session's target at generation `stamp`: how many times
    /// it took a new value up to then.
    fn value_at(&self, s: &State, i: usize, stamp: u8) -> u8 {
        let through = (1u32 << (u32::from(stamp) + 1)) - 1;
        u8::try_from(u32::from(s.daemon.valued[i]) & through)
            .map_or(0, |bits| u8::try_from(bits.count_ones()).expect("few bits"))
    }

    /// `delivery_entry_update` for a pass of this profile (0) at generation
    /// `pass_stamp` and the entry the session has, `(owner, stamp)`, with the
    /// consumed publication as the model has it: a Live session is this
    /// profile's, a Moved one the other's, any other is not a target, each at
    /// the consumed generation.
    fn entry_update(
        &self,
        s: &State,
        i: usize,
        change: DeliveryChange,
        entry: Option<(u8, u8)>,
        pass_owner: u8,
        pass_stamp: u8,
    ) -> EntryUpdate {
        // The model takes membership, profile and generation from the consumed
        // publication, as production does. In `lagging_membership`, reading
        // the worker's live state instead changes no end state: an old pass
        // that registers a pending entry for a departed target is settled by
        // the next pass either way.
        let member = s.daemon.member[i];
        let (zero, one) = (0u8, 1u8);
        let consumed = u64::from(s.daemon.stamp[i]);
        let current = match member {
            Member::This => CurrentTarget::Target(Stamped {
                target: &zero,
                generation: consumed,
            }),
            Member::Other => CurrentTarget::Target(Stamped {
                target: &one,
                generation: consumed,
            }),
            Member::Neither => CurrentTarget::NotTarget,
        };
        let pass = Stamped {
            target: if pass_owner == 0 { &zero } else { &one },
            generation: u64::from(pass_stamp),
        };
        if self.mutant == Mutant::SettleUnconditionally {
            return delivery_entry_update(change, Some(pass), CurrentTarget::Unknown, pass);
        }
        let owner = entry.map(|(owner, _)| owner);
        let entry = entry
            .zip(owner.as_ref())
            .map(|((_, stamp), owner)| Stamped {
                target: owner,
                generation: u64::from(stamp),
            });
        delivery_entry_update(change, entry, current, pass)
    }

    /// The pass's generation of a session's target.
    fn pass_stamp(&self, s: &State, pass: u8, i: usize) -> u8 {
        s.daemon.passes[usize::from(pass)]
            .as_ref()
            .map_or(0, |pass| pass.stamps[i])
    }

    /// Whose list a session with this lifecycle state is in.
    fn member_of(life: Life) -> Member {
        match life {
            Life::Live => Member::This,
            Life::Moved => Member::Other,
            Life::Parked | Life::Closed => Member::Neither,
        }
    }

    /// The session's target changed in the published list.
    fn target_changed(&self, s: &mut State, i: usize) {
        s.daemon.channel[i] += 1;
        s.daemon.channel_member[i] = Self::member_of(s.workers[i].life);
        if !self.lagging {
            self.consume(s, i);
        }
    }

    /// The coordinator consumes the newest publication of a session's target:
    /// the one copy moves on, and the entry of the target that left ends.
    fn consume(&self, s: &mut State, i: usize) {
        let old = s.daemon.stamp[i];
        s.daemon.stamp[i] = s.daemon.channel[i];
        s.daemon.member[i] = s.daemon.channel_member[i];
        // The coordinator concludes the old target's entry only when the
        // session's target changed in place: a session that dropped out of the
        // list (a Move holds it) and came back is not compared with the target
        // it had.
        let in_place = std::mem::take(&mut s.daemon.retargeted[i]);
        if in_place
            && let Some(delivery) = s.daemon.delivery[i]
            && delivery.owner == 0
            && delivery.stamp == old
        {
            s.daemon.delivery[i] = Some(Deliv {
                state: DState::Concluded { confirmed: false },
                ..delivery
            });
        }
    }

    /// The pass registers its deliveries and queues its jobs.
    fn register_pass(&self, s: &mut State, slot: usize) {
        let Some(pass) = s.daemon.passes[slot].as_mut() else {
            return;
        };
        pass.registered = true;
        let targets = pass.targets;
        let stamps = pass.stamps;
        let slot = u8::try_from(slot).expect("slot");
        for (i, taken) in targets.iter().enumerate().take(self.sessions) {
            if !taken {
                continue;
            }
            let entry = s.daemon.delivery[i].map(|delivery| (delivery.owner, delivery.stamp));
            // The rule decides with no entry as well: a target that is no
            // longer the session's current one registers nothing. The mutant
            // skips it when the registry is empty.
            let allowed = (entry.is_none() && self.mutant == Mutant::EmptyEntrySkipsTheRule)
                || self.entry_update(s, i, DeliveryChange::Register, entry, 0, stamps[i])
                    == EntryUpdate::Replace;
            if allowed {
                // A registration for a target that is no longer the
                // session's current one is stale.
                if s.daemon.member[i] != Member::This {
                    s.ev.registered_for_a_departed_target = true;
                }
                self.begin_delivery(s, i, stamps[i]);
            }
            if s.daemon.jobs[i].phase == JPhase::Idle {
                s.daemon.jobs[i] = Job {
                    phase: JPhase::Queued,
                    pass: slot,
                    ..IDLE_JOB
                };
            } else {
                // The session's earlier delivery finishes first.
                s.daemon.waiting[i] = Some(slot);
            }
        }
        self.end_pass_if_done(s);
    }

    /// The login the pass's readings were taken of, as the daemon's registry
    /// sees it now.
    fn current_fingerprint(&self, s: &State) -> Option<&'static LoginFingerprint> {
        s.canon.map(|login| fingerprint_ref(login.g))
    }

    /// The parent's wait on the child whose turn failed, from the registry.
    fn verdict(&self, s: &State, i: usize) -> Option<LoginFailureVerdict> {
        let d = &s.daemon;
        let failure = d.failure[i]?;
        let w = &s.workers[i];
        let failed = tok_ref(failure.token);
        let conclusion = failure.concl.map(|concl| match concl {
            Concl::Refused(token) => {
                LoginConclusion::Refused(LoginFingerprint::AccessToken(tok(token)))
            }
            Concl::Delivered { renewed } => LoginConclusion::Delivered { renewed },
            Concl::Renewed => LoginConclusion::Renewed,
            Concl::Unrefused => LoginConclusion::Unrefused(String::new()),
        });
        let delivery = d.delivery[i]
            .filter(|delivery| delivery.owner == 0)
            .map(|delivery| match delivery.state {
                DState::Pending => LoginDeliveryState::Pending,
                DState::Concluded { .. } => LoginDeliveryState::Concluded {
                    reason: String::new(),
                },
            });
        let view = d.view[i]
            .filter(|view| !(self.mutant == Mutant::OtherProfileViewIgnored && view.moved));
        let held = view.and_then(|view| view.held).map(tok_ref);
        let intent = view.and_then(|view| view.intent).map(tok_ref);
        let predicted = (self.mutant == Mutant::DaemonPredictsRetry
            && matches!(d.delivery[i], Some(delivery) if delivery.state != DState::Pending))
        .then_some(failed);
        let current = self.current_fingerprint(s);
        Some(hold_verdict(&HoldFacts {
            failed: Some(failed),
            conclusion: conclusion.as_ref(),
            delivery,
            view: view.map(|view| ViewFacts {
                observed_through: u64::from(view.through),
                same_profile: !view.moved,
                held,
                retry_intent: if self.mutant == Mutant::RetryOwedIgnored {
                    None
                } else {
                    predicted.or(intent)
                },
            }),
            actor_connected: w.alive
                && matches!(w.life, Life::Live | Life::Moved)
                && self.mutant != Mutant::NoViewMeansNoPublication,
            cause_ordinal: u64::from(failure.ordinal),
            current,
        }))
    }

    /// The kind `desired_login` is asked as: the mutant that stops stripping
    /// asks as a harness whose copies keep the refresh token.
    fn desired_kind(&self) -> HarnessKind {
        if self.mutant == Mutant::DesiredKeepsRefreshToken {
            HarnessKind::Codex
        } else {
            self.kind
        }
    }

    /// What the worker would do for a pass: the login step's view of one job.
    fn step(
        &self,
        job: &Job,
        reply: impl FnOnce(&CredentialSnapshot) -> LoginStepInput,
    ) -> LoginStep {
        let kind = self.kind;
        let canonical = snapshot(kind, job.cur.login);
        let cur_bytes = job
            .cur
            .login
            .map(|login| bytes(kind, login))
            .unwrap_or_default()
            .to_vec();
        let (_, desired) = desired_login(self.desired_kind(), &canonical, &cur_bytes);
        let session = snapshot(kind, job.sess);
        let view = LoginView {
            kind,
            canonical: &canonical,
            desired: &desired,
            session: &session,
            unchanged: job.unchanged,
        };
        match reply(&session) {
            LoginStepInput::Observed => login_step(&view, LoginReply::Observed),
            LoginStepInput::Installed(snap) => {
                let installed = snapshot(kind, snap);
                login_step(&view, LoginReply::Installed(&installed))
            }
            LoginStepInput::Received(login) => {
                let incoming = snapshot(kind, Some(login));
                login_step(
                    &view,
                    LoginReply::Received {
                        incoming: &incoming,
                        holds_refresh_token: credential_holds_refresh_token(
                            kind,
                            &bytes(kind, login),
                        ),
                    },
                )
            }
            LoginStepInput::Adopted {
                incoming,
                installed,
                retained,
            } => {
                let incoming = snapshot(kind, Some(incoming));
                let retained = snapshot(kind, retained);
                login_step(
                    &view,
                    LoginReply::Adopted {
                        incoming: &incoming,
                        installed,
                        retained: &retained,
                    },
                )
            }
        }
    }

    /// Carry out what a step asks that needs no request, until it asks for one
    /// or ends.
    fn advance(&self, s: &mut State, i: usize, mut step: LoginStep) {
        loop {
            match step {
                LoginStep::Push => {
                    s.daemon.jobs[i].phase = JPhase::Ready(Next::Push);
                    return;
                }
                LoginStep::Pull => {
                    s.daemon.jobs[i].phase = JPhase::Ready(Next::Pull);
                    return;
                }
                LoginStep::Adopt => unreachable!("an adoption follows a received copy"),
                LoginStep::Reread { pulled, session } => {
                    // `ProfileLogin::for_target`: the newest published reading.
                    let Some(published) = s.daemon.published else {
                        self.finish(s, i, Finish::Failed);
                        return;
                    };
                    let job = &mut s.daemon.jobs[i];
                    job.cur = published;
                    // Decided against the snapshot `login_step` returned.
                    if self.mutant != Mutant::StaleRereadSession {
                        job.sess = login_of(self.kind, &session);
                    }
                    job.rereads = (job.rereads + 1).min(4);
                    if job.rereads >= 4 {
                        s.ev.job_looped = true;
                    }
                    job.unchanged = false;
                    job.pulled |= pulled;
                    let job = *job;
                    step = self.step(&job, |_| LoginStepInput::Observed);
                }
                LoginStep::Done(end) => {
                    self.finish(s, i, Finish::Done(end));
                    return;
                }
            }
        }
    }

    fn finish(&self, s: &mut State, i: usize, how: Finish) {
        let job = s.daemon.jobs[i];
        self.release_job(s, i);
        let failed = matches!(
            how,
            Finish::Failed
                | Finish::Done(LoginEnd::PushMismatch)
                | Finish::Done(LoginEnd::NoProgress)
        );
        let pushed = matches!(how, Finish::Done(LoginEnd::Pushed));
        let unchanged = match how {
            Finish::Done(LoginEnd::InSync {
                unchanged: true, ..
            }) => Some(job.cur.login),
            _ => None,
        };
        let awaits_worker = !failed && (unchanged.is_some() || pushed);
        if awaits_worker {
            if self.mutant == Mutant::ConcludeOnPush && pushed {
                self.mark_confirmed(s, i);
            }
        } else if !(failed && self.mutant == Mutant::FailedDeliveryStaysPending) {
            let pass_stamp = self.pass_stamp(s, job.pass, i);
            self.end_delivery(s, i, job.req_fp, pass_stamp);
        }
        s.daemon.reported[i] = if failed { Report::Failed } else { Report::Done };
        if let Some(pass) = s.daemon.passes[usize::from(job.pass)].as_mut()
            && pass.trigger == Trigger::Cause(u8::try_from(i).expect("a session index"))
        {
            let basis = if job.evidence.is_some() {
                pass.pinned
            } else {
                None
            };
            pass.outcome = Some(Outcome {
                token: if job.pulled { None } else { job.evidence },
                basis,
                unchanged,
                pushed,
                pulled: job.pulled,
                failed,
                superseded: job.superseded,
            });
        }
        self.end_pass_if_done(s);
    }

    /// The session's job is over: the delivery waiting behind it, if any, is
    /// next.
    fn release_job(&self, s: &mut State, i: usize) {
        s.daemon.jobs[i] = IDLE_JOB;
        if let Some(slot) = s.daemon.waiting[i].take() {
            s.daemon.jobs[i] = Job {
                phase: JPhase::Queued,
                pass: slot,
                ..IDLE_JOB
            };
        }
    }

    fn end_pass_if_done(&self, s: &mut State) {
        for slot in 0..s.daemon.passes.len() {
            let slot_id = u8::try_from(slot).expect("slot");
            let busy = s
                .daemon
                .jobs
                .iter()
                .any(|job| job.phase != JPhase::Idle && job.pass == slot_id)
                || s.daemon.waiting.contains(&Some(slot_id));
            let unregistered = s.daemon.passes[slot]
                .as_ref()
                .is_some_and(|pass| !pass.registered);
            if s.daemon.passes[slot].is_none() || busy || unregistered {
                continue;
            }
            let pass = s.daemon.passes[slot].take().expect("checked");
            if let Trigger::Cause(i) = pass.trigger {
                s.daemon.to_conclude[usize::from(i)] = Some(pass);
            }
        }
        // What a reading was taken for matters only while a pass runs.
        if s.daemon.passes.iter().all(Option::is_none)
            && let Some(published) = s.daemon.published.as_mut()
        {
            published.locked = false;
            published.cause = None;
        }
    }

    /// `RejectedLogins::conclude`, for the failure a pass reconciled.
    fn conclude(&self, s: &mut State, i: usize, pass: &Pass) {
        let Some(failure) = s.daemon.failure[i] else {
            return;
        };
        if failure.ordinal != pass.cause_ordinal {
            return;
        }
        let mut pass = pass.clone();
        if self.mutant == Mutant::SharedEvidenceSlot
            && let Some(outcome) = pass.outcome.as_mut()
        {
            // Judged against whatever reading was taken last.
            let slot = s.daemon.locked_slot;
            outcome.token = slot.and_then(|slot| slot.login.map(|login| login.g));
            outcome.basis = slot;
        }
        let pass = &pass;
        let cause = CredentialSyncCause {
            session_id: sid(i),
            ordinal: u64::from(failure.ordinal),
            reason: CredentialSyncReason::AuthenticationFailure,
            login_fingerprint: Some(tok(failure.token)),
        };
        let outcomes = pass
            .outcome
            .map(|outcome| {
                let mut actions = Vec::new();
                if outcome.pushed {
                    actions.push(CredentialSyncAction::Pushed);
                }
                if outcome.pulled {
                    actions.push(CredentialSyncAction::Pulled);
                }
                vec![CredentialSyncOutcome {
                    session_id: sid(i),
                    current_access_token: outcome.token.map(tok),
                    unchanged_login: outcome.unchanged.map(|login| snapshot(self.kind, login)),
                    outcome: if outcome.failed {
                        Err("the login step failed".into())
                    } else {
                        Ok(actions)
                    },
                    step_failures: Vec::new(),
                }]
            })
            .unwrap_or_default();
        let result = CredentialSyncResult {
            profile_id: "p".into(),
            trigger: Some(cause.clone()),
            failure: None,
            partial: false,
            outcomes,
        };
        let profile = HarnessProfile::new(self.kind, "/profile");
        let conclusion = RejectedLogins::sync_conclusion(&result, &cause, Some(&profile));
        let concl = match conclusion {
            LoginConclusion::Refused(LoginFingerprint::AccessToken(token)) => {
                if self.mutant == Mutant::NoRefusalConcluded {
                    Concl::Unrefused
                } else {
                    let g = gen_of(&token);
                    // The refusal rests on a reading taken under the native
                    // lock, after this failure, that `refusal_verdict` reads
                    // as the token that failed.
                    let evidenced =
                        pass.outcome
                            .and_then(|outcome| outcome.basis)
                            .is_some_and(|basis| {
                                let login_token = basis.login.map(|login| tok(login.g));
                                let failed = tok(failure.token);
                                refusal_verdict(&RefusalEvidence {
                                    failed: Some(&failed),
                                    login_token: login_token.as_deref(),
                                    login_under_lock: basis.locked,
                                    pinned: Some(PinnedReading {
                                        under_lock: basis.locked,
                                        same_bytes: true,
                                    }),
                                }) == AuthenticationVerdict::CurrentLoginRefused
                                    && basis.cause
                                        == Some((u8::try_from(i).expect("index"), failure.ordinal))
                            });
                    if !evidenced {
                        s.ev.refused_without_evidence = true;
                    }
                    if pass.outcome.is_some_and(|outcome| outcome.superseded) {
                        s.ev.refused_a_replaced_login = true;
                    }
                    s.daemon.refusal = Some(g);
                    Concl::Refused(g)
                }
            }
            LoginConclusion::Refused(_) => Concl::Unrefused,
            LoginConclusion::Delivered { renewed } => Concl::Delivered { renewed },
            LoginConclusion::Renewed => Concl::Renewed,
            LoginConclusion::Unrefused(_) => Concl::Unrefused,
        };
        s.daemon.failure[i] = Some(Failure {
            concl: Some(concl),
            ..failure
        });
    }

    /// The worker acts on a request in one transition and returns its
    /// outcome. `None` when the worker is not there.
    fn serve(
        &self,
        s: &mut State,
        i: usize,
        next: Next,
        job: &Job,
        refuse: bool,
    ) -> Option<Flight> {
        if !s.workers[i].alive {
            return None;
        }
        if s.workers[i].op != Op::None || s.workers[i].life != Life::Live {
            s.ev.sent_while_unavailable = true;
        }
        if refuse {
            return Some(Flight {
                next,
                refused: true,
                snap: None,
            });
        }
        let kind = self.kind;
        let held = s.workers[i].held;
        Some(match next {
            Next::State => Flight {
                next,
                refused: false,
                snap: held,
            },
            Next::Pull => Flight {
                next,
                refused: held.is_none(),
                snap: held,
            },
            Next::Push => {
                // What is sent is what `desired_login` returns; the worker
                // keeps the login those bytes are of.
                let canonical = snapshot(kind, job.cur.login);
                let cur_bytes = job
                    .cur
                    .login
                    .map(|login| bytes(kind, login))
                    .unwrap_or_default()
                    .to_vec();
                let (incoming_bytes, incoming_snap) =
                    desired_login(self.desired_kind(), &canonical, &cur_bytes);
                let incoming_snap = if canonical.present {
                    CredentialSnapshot::of(kind, &incoming_bytes)
                } else {
                    incoming_snap
                };
                let incoming = login_of(kind, &incoming_snap);
                // A login the worker rejected is not sent again while the session's
                // target is the generation it was rejected at, and the worker's
                // copy is what it read back.
                let value = self.value_at(s, i, self.pass_stamp(s, job.pass, i));
                if s.ev.rejected.is_some_and(|(fp, read_back, rejected_at)| {
                    Some(fp) == job.req_fp && read_back == held && rejected_at == value
                }) {
                    s.ev.repeated_rejected_install = true;
                }
                let current = (
                    snapshot(kind, held),
                    held.map(|l| bytes(kind, l)).unwrap_or_default().to_vec(),
                );
                let replace = incoming.is_some()
                    && (self.mutant == Mutant::WorkerInstallsUnconditionally
                        || install_outcome(
                            InstallPolicy::SessionCopy,
                            kind,
                            (&current.0, &current.1),
                            (&incoming_snap, &incoming_bytes),
                        ) == InstallOutcome::Replace);
                if replace {
                    if held.is_some_and(|old| incoming.is_some_and(|new| new.g < old.g)) {
                        s.ev.regressed = true;
                    }
                    s.workers[i].held = incoming;
                    if s.workers[i].alter_next {
                        // The install did not take: it reads back as the
                        // previous generation.
                        s.workers[i].alter_next = false;
                        s.workers[i].held = incoming.map(|login| Login {
                            g: login.g.saturating_sub(1).max(1),
                            ..login
                        });
                    }
                    if s.workers[i].failed.is_some() && self.mutant == Mutant::RetryOnlyOnInstall {
                        s.workers[i].installed_since_failure = true;
                    }
                }
                Flight {
                    next,
                    refused: false,
                    snap: s.workers[i].held,
                }
            }
        })
    }

    /// The daemon hears a reply, or hears that there is none.
    fn complete(&self, s: &mut State, i: usize, flight: Flight, delivered: bool) {
        if !delivered || flight.refused {
            self.finish(s, i, Finish::Failed);
            return;
        }
        let kind = self.kind;
        let job = s.daemon.jobs[i];
        match flight.next {
            Next::State => {
                // The worker's copy is the one a rejected install read back
                // as: the same login is not sent again.
                let value = self.value_at(s, i, self.pass_stamp(s, job.pass, i));
                if s.daemon.rejection[i].is_some_and(|rejection| {
                    Some(rejection.fp) == job.req_fp
                        && rejection.read_back == flight.snap
                        && rejection.value == value
                }) {
                    self.finish(s, i, Finish::Failed);
                    return;
                }
                s.daemon.jobs[i].sess = flight.snap;
                let job = s.daemon.jobs[i];
                let step = self.step(&job, |_| LoginStepInput::Observed);
                self.advance(s, i, step);
            }
            Next::Push => {
                let step = self.step(&job, |_| LoginStepInput::Installed(flight.snap));
                if step == LoginStep::Done(LoginEnd::PushMismatch)
                    && let Some(fp) = job.req_fp
                {
                    let pass_stamp = self.pass_stamp(s, job.pass, i);
                    let value = self.value_at(s, i, pass_stamp);
                    s.ev.rejected = Some((fp, flight.snap, value));
                    // The evidence is kept while the install is of the profile's
                    // current login and the consumed publication does not give
                    // the session another target (it may be out of the list and
                    // come back unchanged), whatever the generation or whose
                    // entry it is now. The mutant also needs the pass to own the
                    // entry, as the status write does.
                    let owns_entry = s.daemon.delivery[i].is_some_and(|delivery| {
                        delivery.fp == fp
                            && self.entry_update(
                                s,
                                i,
                                DeliveryChange::Conclude,
                                Some((delivery.owner, delivery.stamp)),
                                0,
                                pass_stamp,
                            ) == EntryUpdate::Replace
                    });
                    let current_login = s
                        .daemon
                        .published
                        .and_then(|reading| self.delivery_fp(&reading))
                        == Some(fp);
                    let current_target = match s.daemon.member[i] {
                        Member::This => value == self.value_at(s, i, s.daemon.stamp[i]),
                        Member::Neither => true,
                        Member::Other => false,
                    };
                    if current_login
                        && current_target
                        && (self.mutant != Mutant::EvidenceNeedsGeneration || owns_entry)
                    {
                        s.daemon.rejection[i] = Some(Rejection {
                            fp,
                            read_back: flight.snap,
                            value,
                        });
                    }
                }
                if step == LoginStep::Done(LoginEnd::PushMismatch)
                    && let Some(delivery) = s.daemon.delivery[i]
                    && Some(delivery.fp) == job.req_fp
                    && self.entry_update(
                        s,
                        i,
                        DeliveryChange::Conclude,
                        Some((delivery.owner, delivery.stamp)),
                        0,
                        self.pass_stamp(s, job.pass, i),
                    ) == EntryUpdate::Replace
                {
                    s.daemon.delivery[i] = Some(Deliv {
                        state: DState::Concluded { confirmed: false },
                        ..delivery
                    });
                }
                self.advance(s, i, step);
            }
            Next::Pull => {
                let received = flight.snap.expect("a refused read has no copy");
                let step = self.step(&job, |_| LoginStepInput::Received(received));
                if step != LoginStep::Adopt {
                    self.advance(s, i, step);
                    return;
                }
                // The profile's owner adopts under its decision lock and the
                // native login lock, rereading the destination.
                let canon = snapshot(kind, s.canon);
                let canon_bytes = s.canon.map(|l| bytes(kind, l)).unwrap_or_default().to_vec();
                let incoming = snapshot(kind, Some(received));
                let incoming_bytes = bytes(kind, received).to_vec();
                let installed = install_outcome(
                    InstallPolicy::Canonical,
                    kind,
                    (&canon, &canon_bytes),
                    (&incoming, &incoming_bytes),
                ) == InstallOutcome::Replace;
                let published_before = s
                    .daemon
                    .published
                    .map(|reading| snapshot(kind, reading.login));
                if installed {
                    s.canon = Some(received);
                }
                let retained = if installed { Some(received) } else { s.canon };
                if installed || published_before != Some(snapshot(kind, retained)) {
                    s.daemon.published = Some(Reading {
                        login: s.canon,
                        locked: false,
                        cause: None,
                        error: false,
                    });
                    s.daemon.pulled = true;
                }
                let job = s.daemon.jobs[i];
                let step = self.step(&job, |_| LoginStepInput::Adopted {
                    incoming: received,
                    installed,
                    retained,
                });
                if installed {
                    s.daemon.jobs[i].pulled = true;
                }
                self.advance(s, i, step);
            }
        }
    }

    fn drop_view(s: &mut State, i: usize) {
        s.daemon.view[i] = None;
    }

    fn release(&self, s: &mut State, i: usize) {
        if s.daemon.owed[i] && self.mutant != Mutant::NoWakeOnRelease {
            s.daemon.owed[i] = false;
            s.daemon.wake[i] = true;
        }
    }
}

/// The reply a step is asked about, before the model borrows snapshots for it.
enum LoginStepInput {
    Observed,
    Installed(Snap),
    Received(Login),
    Adopted {
        incoming: Login,
        installed: bool,
        retained: Snap,
    },
}

impl Model for Delivery {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        assert!(
            self.budget.crash > 0 && self.budget.worker_crash > 0 && self.budget.lost > 0,
            "a scenario may not disable a fault: daemon crash, worker crash or lost reply"
        );
        let mut workers = [Self::worker(None), Self::worker(None)];
        for (index, worker) in workers.iter_mut().enumerate() {
            if index < self.sessions {
                worker.held = self.held[index];
                if index == 0 && self.failed_at_start {
                    worker.ordinal = 2;
                    worker.last_prompt = 1;
                    worker.failed = Some(Failed {
                        token: 1,
                        accepted: 1,
                        terminal: 2,
                    });
                    if self.cancelled_at_start {
                        worker.ordinal = 3;
                        worker.withdrawn = Some(3);
                    }
                }
            } else {
                worker.life = Life::Closed;
                worker.alive = false;
            }
        }
        let mut view = [None; S];
        for (index, worker) in workers.iter().enumerate() {
            // The daemon is up and its workers are connected and have
            // published.
            if index < self.sessions {
                view[index] = Some(self.publication(worker));
            }
        }
        vec![State {
            canon: self.canon,
            valid_from: self.valid_from,
            renewing: self.renewing,
            unreadable: false,
            daemon: Daemon {
                published: None,
                passes: [None, None],
                waiting: [None; S],
                stamp: [0; S],
                channel: [0; S],
                member: [Member::This; S],
                channel_member: [Member::This; S],
                retargeted: [false; S],
                ticks: self.ticks,
                owed: [false; S],
                wake: [false; S],
                pulled: false,
                sync_now: false,
                delivery: [None; S],
                rejection: [None; S],
                valued: [0; S],
                view,
                failure: [None; S],
                pending_cause: [false; S],
                jobs: [IDLE_JOB; S],
                reported: [Report::None; S],
                refusal: None,
                locked_slot: None,
                to_conclude: [None, None],
            },
            workers,
            flights: [None; S],
            budget: self.budget.clone(),
            ev: Events::default(),
        }]
    }

    #[allow(clippy::too_many_lines)]
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        let d = &s.daemon;
        let b = &s.budget;
        // The coordinator starts a pass.
        let idle = d.passes.iter().all(Option::is_none);
        if d.passes.iter().flatten().count() < self.max_passes {
            if d.ticks > 0 && self.needs_attention(s) && idle {
                out.push(Action::Start(Trigger::Tick, false));
            }
            for i in 0..self.sessions {
                let index = u8::try_from(i).expect("index");
                if d.pending_cause[i] {
                    // The locked read waits for a renewal; if it cannot take
                    // the lock in time, it reads plainly.
                    out.push(Action::Start(Trigger::Cause(index), !s.renewing));
                }
                // Scoped wakes and pulls start when no pass runs, and so
                // does the periodic pass: the overlap that matters is a
                // periodic pass still delivering when a renewal's pass and
                // a failure's pass start.
                if d.wake[i] && idle {
                    out.push(Action::Start(Trigger::Wake(index), false));
                }
            }
            if d.pulled && idle {
                out.push(Action::Start(Trigger::Pulled, false));
            }
            if d.sync_now {
                out.push(Action::Start(Trigger::Renewed, false));
            }
        }
        for (slot, pass) in d.passes.iter().enumerate() {
            if pass.as_ref().is_some_and(|pass| !pass.registered) {
                out.push(Action::Register(slot));
            }
        }
        for i in 0..self.sessions {
            let w = &s.workers[i];
            // The other profile's pass runs once its publication is consumed;
            // the mutant never queues it.
            if d.member[i] == Member::Other
                && self.mutant != Mutant::SkipWithoutSettling
                && d.delivery[i].is_none_or(|delivery| delivery.owner != 1)
            {
                out.push(Action::OtherPass(i));
            }
            // Jobs and their requests.
            match d.jobs[i].phase {
                JPhase::Queued => out.push(Action::JobStart(i)),
                JPhase::Ready(_) => {
                    out.push(Action::Send(i, false));
                    if b.refuse > 0 && self.fault_on(i) {
                        out.push(Action::Send(i, true));
                    }
                }
                JPhase::Waiting | JPhase::Idle => {}
            }
            if let Some(flight) = s.flights[i] {
                // Adoption waits for a renewal that holds the native lock.
                if !(flight.next == Next::Pull && s.renewing) {
                    out.push(Action::Deliver(i));
                }
                if b.lost > 0 && self.fault_on(i) {
                    out.push(Action::Lose(i));
                }
            }
            // What the daemon learns of the worker.
            if self.publishes(w) && d.view[i] != Some(self.recorded(d.view[i], self.publication(w)))
            {
                out.push(Action::Publish(i));
            }
            if d.to_conclude[i].is_some() {
                out.push(Action::Conclude(i));
            }
            if let Some(failed) = w.failed
                && w.alive
                && w.life == Life::Live
                && d.failure[i].is_none_or(|failure| failure.ordinal != failed.terminal)
            {
                out.push(Action::Accept(i));
            }
            // What the worker does on its own.
            if w.alive && w.life == Life::Live {
                if b.turns > 0 && w.turn == Turn::Idle {
                    out.push(Action::TurnStart(i));
                }
                if b.withdraw > 0 && w.failed.is_some() {
                    out.push(Action::Withdraw(i));
                }
                if b.configure > 0 && w.last_prompt == 0 && w.turn == Turn::Idle {
                    out.push(Action::Configure(i));
                }
                if b.hold > 0 && !w.hold {
                    out.push(Action::HoldOn(i));
                }
                if b.refresh > 0 && self.fault_on(i) && w.held.is_some_and(|login| login.refresh) {
                    out.push(Action::WorkerRefresh(i));
                }
            }
            if b.retarget > 0 && self.fault_on(i) && w.alive && w.life == Life::Live {
                out.push(Action::Retarget(i));
            }
            if b.flicker > 0
                && self.fault_on(i)
                && w.life == Life::Live
                && d.channel_member[i] == Member::This
            {
                out.push(Action::ListLeave(i));
            }
            if w.life == Life::Live && d.channel_member[i] == Member::Neither {
                out.push(Action::ListReturn(i));
            }
            if d.channel[i] != d.stamp[i] {
                out.push(Action::Consume(i));
            }
            if b.alter > 0 && self.fault_on(i) && w.alive && w.life == Life::Live && !w.alter_next {
                out.push(Action::AlterInstall(i));
            }
            if w.hold {
                out.push(Action::HoldOff(i));
            }
            if matches!(w.turn, Turn::Running(_)) {
                out.push(Action::TurnEnd(i));
            }
            if self.retry_enabled(w) {
                out.push(Action::Retry(i));
            }
            // Lifecycle and leases.
            let free = !Self::holds_connection(&d.jobs[i])
                || self.mutant == Mutant::LifecycleSkipsConnectionWait;
            let quiet = !Self::holds_connection(&d.jobs[i]);
            if w.alive && w.life == Life::Live && w.op == Op::None && !w.leased {
                if b.leases > 0 && quiet && self.fault_on(i) {
                    out.push(Action::LeaseBegin(i));
                }
                if b.ops > 0 && free && self.fault_on(i) {
                    out.push(Action::OpBegin(i, Op::Fence));
                    out.push(Action::OpBegin(i, Op::Close));
                }
                if b.parks > 0 && quiet && w.turn == Turn::Idle && self.fault_on(i) {
                    out.push(Action::Park(i));
                }
            }
            if w.leased {
                out.push(Action::LeaseEnd(i));
            }
            if w.op != Op::None {
                out.push(Action::OpEnd(i, false));
                if w.op == Op::Fence && b.moves > 0 {
                    out.push(Action::OpEnd(i, true));
                }
            }
            if w.life == Life::Parked {
                out.push(Action::Wake(i));
            }
            // Crashes and recoveries.
            if w.alive && b.worker_crash > 0 && self.fault_on(i) {
                out.push(Action::WorkerCrash(i));
            }
            if !w.alive && matches!(w.life, Life::Live | Life::Moved) {
                out.push(Action::WorkerRecover(i));
            }
        }
        if b.unreadable > 0 && !s.unreadable {
            out.push(Action::LoginUnreadable);
        }
        if s.unreadable {
            out.push(Action::LoginReadable);
        }
        if !s.renewing && s.canon.is_some() {
            if b.renew > 0 {
                out.push(Action::RenewBegin);
            }
            if b.revoke > 0 {
                out.push(Action::Revoke);
            }
        }
        if s.renewing {
            out.push(Action::RenewEnd);
        }
        if b.crash > 0 {
            out.push(Action::DaemonCrash);
        }
    }

    #[allow(clippy::too_many_lines)]
    fn next_state(&self, last: &State, action: Action) -> Option<State> {
        let mut s = last.clone();
        let kind = self.kind;
        match action {
            Action::Start(trigger, locked) => {
                match trigger {
                    Trigger::Tick => s.daemon.ticks -= 1,
                    Trigger::Cause(i) => s.daemon.pending_cause[usize::from(i)] = false,
                    Trigger::Wake(i) => s.daemon.wake[usize::from(i)] = false,
                    Trigger::Pulled => s.daemon.pulled = false,
                    Trigger::Renewed => s.daemon.sync_now = false,
                }
                let cause = match trigger {
                    Trigger::Cause(i) => {
                        s.daemon.failure[usize::from(i)].map(|failure| (i, failure.ordinal))
                    }
                    _ => None,
                };
                let reading = Reading {
                    login: if s.unreadable { None } else { s.canon },
                    locked,
                    cause,
                    error: s.unreadable,
                };
                if self.mutant != Mutant::PassReusesStaleReading || s.daemon.published.is_none() {
                    s.daemon.published = Some(reading);
                }
                if self.mutant == Mutant::SharedEvidenceSlot {
                    s.daemon.locked_slot = Some(reading);
                }
                let slot = s
                    .daemon
                    .passes
                    .iter()
                    .position(Option::is_none)
                    .expect("a free pass slot");
                let mut targets = [false; S];
                for (i, target) in targets.iter_mut().enumerate().take(self.sessions) {
                    let wanted = match trigger {
                        Trigger::Wake(only) => usize::from(only) == i,
                        _ => true,
                    };
                    *target = wanted && s.daemon.member[i] == Member::This;
                }
                // The pass takes its targets, and their generations, from the
                // publication the registry holds; the mutant reads the channel,
                // which can be ahead of it.
                let stamps = if self.mutant == Mutant::PassReadsNewerPublication {
                    s.daemon.channel
                } else {
                    s.daemon.stamp
                };
                s.daemon.passes[slot] = Some(Pass {
                    trigger,
                    pinned: cause.map(|_| reading),
                    cause_ordinal: cause.map_or(0, |(_, ordinal)| ordinal),
                    outcome: None,
                    targets,
                    stamps,
                    registered: false,
                });
                if !self.split_start {
                    self.register_pass(&mut s, slot);
                }
            }
            Action::OtherPass(i) => {
                // The new profile's pass takes the session from the consumed
                // publication and registers or settles its entry through the
                // one rule, replacing the old profile's.
                let entry = s.daemon.delivery[i].map(|delivery| (delivery.owner, delivery.stamp));
                let stamp = s.daemon.stamp[i];
                if self.entry_update(&s, i, DeliveryChange::Register, entry, 1, stamp)
                    == EntryUpdate::Replace
                {
                    s.daemon.rejection[i] = None;
                    s.daemon.delivery[i] = Some(Deliv {
                        fp: 0,
                        owner: 1,
                        stamp,
                        // It registers a delivery of its own when it has a login
                        // to deliver, and settles when it has none.
                        state: if self.q_registers {
                            DState::Pending
                        } else {
                            DState::Concluded { confirmed: false }
                        },
                    });
                }
            }
            Action::Register(slot) => {
                if s.daemon.passes[slot]
                    .as_ref()
                    .is_none_or(|pass| pass.registered)
                {
                    return None;
                }
                self.register_pass(&mut s, slot);
            }
            Action::JobStart(i) => {
                let w = s.workers[i].clone();
                if self.busy(&w) {
                    // The actor refuses the job and wakes the session when it
                    // can take one.
                    self.release_job(&mut s, i);
                    s.daemon.reported[i] = Report::Deferred;
                    s.daemon.owed[i] = true;
                    self.end_pass_if_done(&mut s);
                    return Some(s);
                }
                let mut facts = TargetFacts::current();
                facts.record = match w.life {
                    Life::Live => RecordFacts::Present,
                    Life::Parked => RecordFacts::NotPollable,
                    Life::Moved => RecordFacts::OtherProfile,
                    Life::Closed => RecordFacts::Absent,
                };
                facts.closing = w.op == Op::Close;
                facts.move_fenced = w.op == Op::Fence;
                if self.mutant == Mutant::AdmissionIgnoresLifecycle {
                    facts.closing = false;
                    facts.move_fenced = false;
                }
                if !target_admission(&facts).is_admitted() {
                    self.release_job(&mut s, i);
                    s.daemon.reported[i] = Report::Deferred;
                    self.end_pass_if_done(&mut s);
                    return Some(s);
                }
                let Some(published) = s.daemon.published.filter(|reading| !reading.error) else {
                    s.daemon.jobs[i].phase = JPhase::Ready(Next::State);
                    self.finish(&mut s, i, Finish::Failed);
                    return Some(s);
                };
                let job_pass = s.daemon.jobs[i].pass;
                let pinned = s.daemon.passes[usize::from(job_pass)]
                    .as_ref()
                    .and_then(|pass| {
                        (pass.trigger == Trigger::Cause(u8::try_from(i).expect("index")))
                            .then_some(pass.pinned)
                            .flatten()
                    });
                // The failed session is delivered the newest login; only its
                // evidence comes from the pass's own reading.
                // (3df2924ed: the mutant delivers and judges the pinned one.)
                let cur = match (self.mutant, pinned) {
                    (Mutant::PinnedLoginDelivered, Some(pinned)) => pinned,
                    _ => published,
                };
                let evidence = pinned.and_then(|pinned| {
                    let published = cur;
                    let login_token = published.login.map(|login| tok(login.g));
                    let unlocked = self.mutant == Mutant::UnlockedEvidenceAccepted;
                    let token = locked_evidence(&RefusalEvidence {
                        failed: None,
                        login_token: login_token.as_deref(),
                        login_under_lock: published.locked || unlocked,
                        pinned: Some(PinnedReading {
                            under_lock: pinned.locked || unlocked,
                            same_bytes: pinned.login == published.login,
                        }),
                    })
                    .map(gen_of);
                    match self.mutant {
                        Mutant::FailedTokenJudgedCurrent => {
                            s.daemon.failure[i].map(|failure| failure.token)
                        }
                        _ => token,
                    }
                });
                s.daemon.jobs[i] = Job {
                    phase: JPhase::Ready(Next::State),
                    pass: job_pass,
                    cur,
                    sess: None,
                    unchanged: true,
                    pulled: false,
                    req_fp: self.delivery_fp(&cur),
                    evidence,
                    rereads: 0,
                    superseded: pinned.is_some_and(|pinned| {
                        published.login.map_or(0, |login| login.g)
                            > pinned.login.map_or(0, |login| login.g)
                    }),
                };
            }
            Action::Send(i, refuse) => {
                let JPhase::Ready(next) = s.daemon.jobs[i].phase else {
                    return None;
                };
                if refuse {
                    s.budget.refuse -= 1;
                }
                let job = s.daemon.jobs[i];
                match self.serve(&mut s, i, next, &job, refuse) {
                    Some(flight) => {
                        s.flights[i] = Some(flight);
                        s.daemon.jobs[i].phase = JPhase::Waiting;
                    }
                    // The connection is gone: the request fails at once.
                    None => self.finish(&mut s, i, Finish::Failed),
                }
            }
            Action::Deliver(i) => {
                let flight = s.flights[i].take()?;
                self.complete(&mut s, i, flight, true);
            }
            Action::Lose(i) => {
                let flight = s.flights[i].take()?;
                s.budget.lost -= 1;
                s.ev.lost |= lost_bit(flight.next, flight.refused);
                self.complete(&mut s, i, flight, false);
            }
            Action::Publish(i) => {
                let view = self.recorded(s.daemon.view[i], self.publication(&s.workers[i]));
                s.daemon.view[i] = Some(view);
                if let Some(delivery) = s.daemon.delivery[i]
                    && delivery.state == DState::Pending
                    && fp(
                        kind,
                        view.held.map(|g| Login {
                            g,
                            refresh: !kind.copies_omit_refresh_token(),
                        }),
                    ) == Some(delivery.fp)
                {
                    self.mark_confirmed(&mut s, i);
                }
            }
            Action::Conclude(i) => {
                let pass = s.daemon.to_conclude[i].take()?;
                self.conclude(&mut s, i, &pass);
            }
            Action::Accept(i) => {
                let failed = s.workers[i].failed?;
                // A newer failure replaces the older registered one.
                s.daemon.failure[i] = Some(Failure {
                    token: failed.token,
                    ordinal: failed.terminal,
                    concl: None,
                });
                s.daemon.pending_cause[i] = true;
            }
            Action::TurnStart(i) => {
                s.budget.turns -= 1;
                let w = &mut s.workers[i];
                w.ordinal += 1;
                w.last_prompt = w.ordinal;
                w.restarted = false;
                w.turn = Turn::Running(w.held.map_or(0, |login| login.g));
            }
            Action::TurnEnd(i) => {
                let valid_from = s.valid_from;
                let w = &mut s.workers[i];
                let Turn::Running(token) = w.turn else {
                    return None;
                };
                w.turn = Turn::Idle;
                if token > 0 && token >= valid_from {
                    w.failed = None;
                } else {
                    w.ordinal += 1;
                    w.failed = Some(Failed {
                        token,
                        accepted: w.last_prompt,
                        terminal: w.ordinal,
                    });
                    w.retried = 0;
                    w.installed_since_failure = false;
                    // A connected daemon hears the completion with the view
                    // that carries its ordinal. One that is not (it crashed
                    // since) learns of it when it reconnects: `Accept`.
                    if s.daemon.view[i].is_some() {
                        let failed = w.failed.expect("just set");
                        let publication = self.recorded(s.daemon.view[i], self.publication(w));
                        s.daemon.view[i] = Some(publication);
                        s.daemon.failure[i] = Some(Failure {
                            token: failed.token,
                            ordinal: failed.terminal,
                            concl: None,
                        });
                        s.daemon.pending_cause[i] = true;
                    }
                }
            }
            Action::Retry(i) => {
                let w = &mut s.workers[i];
                if w.hold || w.turn != Turn::Idle {
                    s.ev.retried_into_busy = true;
                }
                w.retried = 1;
                w.ordinal += 1;
                w.last_prompt = w.ordinal;
                w.turn = Turn::Running(w.held.map_or(0, |login| login.g));
            }
            Action::Withdraw(i) | Action::Configure(i) => {
                if matches!(action, Action::Withdraw(_)) {
                    s.budget.withdraw -= 1;
                } else {
                    s.budget.configure -= 1;
                }
                let w = &mut s.workers[i];
                w.ordinal += 1;
                w.withdrawn = Some(w.ordinal);
            }
            Action::HoldOn(i) => {
                s.budget.hold -= 1;
                s.workers[i].hold = true;
            }
            Action::HoldOff(i) => s.workers[i].hold = false,
            Action::WorkerRefresh(i) => {
                s.budget.refresh -= 1;
                let held = s.workers[i].held?;
                let g = held.g.max(s.canon.map_or(0, |login| login.g)) + 1;
                s.workers[i].held = Some(full(g));
                s.valid_from = g;
                s.daemon.ticks = self.ticks;
            }
            Action::Retarget(i) => {
                s.budget.retarget -= 1;
                s.daemon.retargeted[i] = true;
                self.target_changed(&mut s, i);
                s.daemon.valued[i] |= 1 << s.daemon.channel[i];
            }
            Action::ListLeave(i) => {
                s.budget.flicker -= 1;
                s.daemon.channel[i] += 1;
                s.daemon.channel_member[i] = Member::Neither;
                if !self.lagging {
                    self.consume(&mut s, i);
                }
            }
            Action::ListReturn(i) => {
                // The session is wanted again, with the target it had.
                s.daemon.wake[i] = true;
                self.target_changed(&mut s, i);
            }
            Action::Consume(i) => self.consume(&mut s, i),
            Action::AlterInstall(i) => {
                s.budget.alter -= 1;
                s.workers[i].alter_next = true;
            }
            Action::LoginUnreadable => {
                s.budget.unreadable -= 1;
                s.unreadable = true;
            }
            Action::LoginReadable => s.unreadable = false,
            Action::LeaseBegin(i) => {
                s.budget.leases -= 1;
                s.workers[i].leased = true;
            }
            Action::LeaseEnd(i) => {
                s.workers[i].leased = false;
                self.release(&mut s, i);
            }
            Action::OpBegin(i, op) => {
                s.budget.ops -= 1;
                s.workers[i].op = op;
            }
            Action::OpEnd(i, moved) => {
                let w = &mut s.workers[i];
                match w.op {
                    Op::Close => {
                        w.op = Op::None;
                        w.life = Life::Closed;
                        w.alive = false;
                        w.held = None;
                        self.target_changed(&mut s, i);
                        // The registry forgets a session that no longer exists.
                        Self::drop_view(&mut s, i);
                        s.daemon.owed[i] = false;
                        s.daemon.wake[i] = false;
                        s.daemon.delivery[i] = None;
                        s.daemon.rejection[i] = None;
                        s.daemon.failure[i] = None;
                        s.daemon.pending_cause[i] = false;
                        s.daemon.to_conclude[i] = None;
                    }
                    Op::Fence => {
                        w.op = Op::None;
                        if moved {
                            s.budget.moves -= 1;
                            w.life = Life::Moved;
                            s.daemon.owed[i] = false;
                            // The publication changes; the coordinator's consume
                            // and the other profile's pass (`OtherPass`) settle
                            // the session's entry, not this transition.
                            self.target_changed(&mut s, i);
                        } else {
                            // The target list changes: the session is wanted
                            // again.
                            s.daemon.wake[i] = true;
                            self.target_changed(&mut s, i);
                        }
                    }
                    Op::None => return None,
                }
            }
            Action::Park(i) => {
                s.budget.parks -= 1;
                let w = &mut s.workers[i];
                w.life = Life::Parked;
                w.alive = false;
                Self::drop_view(&mut s, i);
                self.target_changed(&mut s, i);
            }
            Action::Wake(i) => {
                let canon = s.canon;
                let w = &mut s.workers[i];
                w.life = Life::Live;
                w.alive = true;
                if self.mutant != Mutant::WakeKeepsStaleLogin && canon.is_some() {
                    let canonical = snapshot(kind, canon);
                    let canon_bytes = canon.map(|l| bytes(kind, l)).unwrap_or_default().to_vec();
                    let (staged, _) = desired_login(self.desired_kind(), &canonical, &canon_bytes);
                    w.held = login_of(kind, &CredentialSnapshot::of(kind, &staged));
                }
                if w.held.map_or(0, |login| login.g) < canon.map_or(0, |login| login.g) {
                    s.ev.stale_wake = true;
                }
                s.daemon.wake[i] = true;
                self.release(&mut s, i);
                self.target_changed(&mut s, i);
            }
            Action::RenewBegin => {
                s.budget.renew -= 1;
                s.renewing = true;
                s.valid_from = s.canon?.g + 1;
            }
            Action::RenewEnd => {
                s.renewing = false;
                s.canon = Some(full(s.valid_from));
                s.daemon.sync_now = true;
                s.daemon.ticks = self.ticks;
            }
            Action::Revoke => {
                s.budget.revoke -= 1;
                s.valid_from = s.canon?.g + 1;
            }
            Action::WorkerCrash(i) => {
                s.budget.worker_crash -= 1;
                let w = &mut s.workers[i];
                w.alive = false;
                w.turn = Turn::Idle;
                w.leased = false;
                Self::drop_view(&mut s, i);
                // The reply to a request in flight is gone with the worker.
                if let Some(flight) = s.flights[i].take() {
                    self.complete(&mut s, i, flight, false);
                }
            }
            Action::WorkerRecover(i) => {
                s.workers[i].alive = true;
                s.workers[i].restarted = self.mutant == Mutant::RestartCountsAsNewerInput;
                self.release(&mut s, i);
            }
            Action::DaemonCrash => {
                s.budget.crash -= 1;
                s.ev.rejected = None;
                let channel = s.daemon.channel;
                let d = &mut s.daemon;
                let refusals = d.refusal;
                *d = Daemon {
                    published: None,
                    passes: [None, None],
                    waiting: [None; S],
                    // The new coordinator consumes the publication as it
                    // stands.
                    stamp: channel,
                    channel,
                    member: d.channel_member,
                    channel_member: d.channel_member,
                    retargeted: [false; S],
                    ticks: self.ticks,
                    owed: [false; S],
                    wake: [false; S],
                    pulled: false,
                    sync_now: false,
                    delivery: [None; S],
                    rejection: [None; S],
                    valued: d.valued,
                    view: [None; S],
                    failure: [None; S],
                    pending_cause: [false; S],
                    jobs: [IDLE_JOB; S],
                    reported: [Report::None; S],
                    refusal: None,
                    locked_slot: None,
                    to_conclude: [None, None],
                };
                let _ = refusals;
                s.flights = [None; S];
                for w in &mut s.workers {
                    // Background work the daemon ran is gone.
                    w.leased = false;
                }
            }
        }
        Some(s)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("no_request_to_an_unavailable_session", |_, s: &State| {
                !s.ev.sent_while_unavailable
            }),
            Property::always("a_push_never_regresses_a_worker", |_, s: &State| {
                !s.ev.regressed
            }),
            Property::always("confirmation_comes_from_the_worker", |_, s: &State| {
                !s.ev.false_confirmation
            }),
            Property::always(
                "a_refusal_has_locked_evidence_of_the_failed_token",
                |_, s: &State| !s.ev.refused_without_evidence,
            ),
            Property::always("a_refusal_is_never_of_a_replaced_login", |_, s: &State| {
                !s.ev.refused_a_replaced_login
            }),
            Property::always(
                "no_claude_copy_carries_a_refresh_token",
                |m: &Delivery, s: &State| {
                    !m.kind.copies_omit_refresh_token()
                        || s.workers
                            .iter()
                            .all(|w| !w.held.is_some_and(|login| login.refresh))
                },
            ),
            Property::always("a_job_settles_without_looping", |_, s: &State| {
                !s.ev.job_looped
            }),
            Property::always(
                "a_pass_registers_nothing_for_a_target_the_session_has_left",
                |_, s: &State| !s.ev.registered_for_a_departed_target,
            ),
            Property::always("a_rejected_install_is_not_sent_again", |_, s: &State| {
                !s.ev.repeated_rejected_install
            }),
            Property::always("a_retry_waits_for_the_gate", |_, s: &State| {
                !s.ev.retried_into_busy
            }),
            Property::always("a_woken_worker_holds_the_current_login", |_, s: &State| {
                !s.ev.stale_wake
            }),
            Property::always(
                "a_deferred_delivery_is_woken_when_the_connection_frees",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| !s.daemon.owed[i] || m.busy(&s.workers[i]))
                },
            ),
            // With a fresh view, a parent is never told to continue a child
            // whose worker still owes the retry.
            Property::always(
                "a_child_is_held_while_its_worker_owes_the_retry",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| {
                        let w = &s.workers[i];
                        let Some(failure) = s.daemon.failure[i] else {
                            return true;
                        };
                        let owes = m.intent(w, true).map(|(_, token)| token) == Some(failure.token)
                            && w.held.map(|login| login.g) != Some(failure.token)
                            && w.alive
                            && w.life == Life::Live;
                        if !owes || s.daemon.view[i] != Some(m.publication(w)) {
                            return true;
                        }
                        matches!(
                            m.verdict(s, i),
                            Some(LoginFailureVerdict::Deciding | LoginFailureVerdict::RetryOwed)
                        )
                    })
                },
            ),
            // The next four hold at rest: when nothing more can happen. The
            // cheap condition is checked first; `is_terminal` computes every
            // successor.
            // A worker that is connected and has published nothing yet will:
            // the wait for its first view is not "no publication".
            Property::always(
                "a_connected_worker_without_a_view_holds_the_child",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| {
                        let w = &s.workers[i];
                        s.daemon.failure[i].is_none()
                            || s.daemon.view[i].is_some()
                            || !(w.alive && w.life == Life::Live)
                            || m.verdict(s, i) == Some(LoginFailureVerdict::Deciding)
                    })
                },
            ),
            // The same as the fresh-view property, for a view that has not
            // caught up with what the worker holds.
            Property::always(
                "a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| {
                        let w = &s.workers[i];
                        let Some(failure) = s.daemon.failure[i] else {
                            return true;
                        };
                        let owes = m.intent(w, true).map(|(_, token)| token) == Some(failure.token)
                            && w.held.map(|login| login.g) != Some(failure.token)
                            && w.alive
                            && w.life == Life::Live;
                        !owes
                            || matches!(
                                m.verdict(s, i),
                                Some(
                                    LoginFailureVerdict::Deciding | LoginFailureVerdict::RetryOwed
                                )
                            )
                    })
                },
            ),
            Property::always(
                "a_worker_that_owes_a_retry_retries",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| {
                        let w = &s.workers[i];
                        !(w.alive
                            && w.life == Life::Live
                            && m.retry(w, true) == RetryDecision::Submit)
                    }) || !crate::model_check::is_terminal(m, s)
                },
            ),
            Property::always(
                "sessions_hold_the_newest_login_or_report_a_failure",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).all(|i| {
                        let w = &s.workers[i];
                        !(w.alive
                            && w.life == Life::Live
                            && w.op == Op::None
                            && s.canon.is_some()
                            && w.held != desired(m.kind, s.canon)
                            && s.daemon.reported[i] != Report::Failed)
                    }) || !crate::model_check::is_terminal(m, s)
                },
            ),
            // At rest, no delivery is still pending for a live, connected
            // session, whatever it holds: a refused install or a request that
            // never reached the worker ends it too.
            Property::always("a_delivery_ends", |m: &Delivery, s: &State| {
                (0..m.sessions).all(|i| {
                    let w = &s.workers[i];
                    !(w.alive
                        && w.life == Life::Live
                        && matches!(s.daemon.delivery[i], Some(delivery) if
                            delivery.state == DState::Pending))
                }) || !crate::model_check::is_terminal(m, s)
            }),
            Property::always("a_childs_wait_ends", |m: &Delivery, s: &State| {
                (0..m.sessions).all(|i| {
                    s.workers[i].life == Life::Moved
                        || !matches!(
                            m.verdict(s, i),
                            Some(LoginFailureVerdict::Deciding | LoginFailureVerdict::RetryOwed)
                        )
                }) || !crate::model_check::is_terminal(m, s)
            }),
            // The same, for a child whose session moved to another profile
            // after its turn failed (#1837).
            Property::always("a_moved_childs_wait_ends", |m: &Delivery, s: &State| {
                (0..m.sessions).all(|i| {
                    s.workers[i].life != Life::Moved
                        || !matches!(
                            m.verdict(s, i),
                            Some(LoginFailureVerdict::Deciding | LoginFailureVerdict::RetryOwed)
                        )
                }) || !crate::model_check::is_terminal(m, s)
            }),
            // A fault fired when its budget is spent.
            Property::sometimes("daemon_crash_fired", |m: &Delivery, s: &State| {
                s.budget.crash < m.budget.crash
            }),
            Property::sometimes("worker_crash_fired", |m: &Delivery, s: &State| {
                s.budget.worker_crash < m.budget.worker_crash
            }),
            Property::sometimes("reply_lost_state", |_, s: &State| {
                s.ev.lost & lost_bit(Next::State, false) != 0
            }),
            Property::sometimes("reply_lost_install", |_, s: &State| {
                s.ev.lost & lost_bit(Next::Push, false) != 0
            }),
            Property::sometimes("reply_lost_read", |_, s: &State| {
                s.ev.lost & lost_bit(Next::Pull, false) != 0
            }),
            Property::sometimes("refusal_lost_state", |_, s: &State| {
                s.ev.lost & lost_bit(Next::State, true) != 0
            }),
            Property::sometimes("refusal_lost_install", |_, s: &State| {
                s.ev.lost & lost_bit(Next::Push, true) != 0
            }),
            Property::sometimes("refusal_lost_read", |_, s: &State| {
                s.ev.lost & lost_bit(Next::Pull, true) != 0
            }),
            Property::sometimes(
                "a_push_is_confirmed_by_the_worker",
                |m: &Delivery, s: &State| {
                    // The newest login was delivered and the worker reported it.
                    s.canon.is_some_and(|canon| canon.g > 1)
                        && (0..m.sessions).any(|i| {
                            s.daemon.delivery[i].is_some_and(|delivery| {
                                delivery.state == DState::Concluded { confirmed: true }
                                    && Some(delivery.fp) == fp(m.kind, s.canon)
                            }) && s.workers[i].held == desired(m.kind, s.canon)
                        })
                },
            ),
            Property::sometimes("a_pulled_login_is_adopted", |m: &Delivery, s: &State| {
                s.canon
                    .is_some_and(|canon| canon.g > m.canon.map_or(0, |login| login.g))
            }),
            Property::sometimes("a_deferred_delivery_is_woken", |m: &Delivery, s: &State| {
                (0..m.sessions)
                    .any(|i| s.daemon.wake[i] && s.daemon.reported[i] == Report::Deferred)
            }),
            Property::sometimes(
                "admission_defers_a_lifecycle_session",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).any(|i| {
                        let w = &s.workers[i];
                        s.daemon.reported[i] == Report::Deferred && w.alive && !w.leased
                    })
                },
            ),
            Property::sometimes(
                "a_pass_outlives_its_sessions_profile",
                |m: &Delivery, s: &State| {
                    s.daemon.passes.iter().flatten().any(|pass| {
                        !pass.registered
                            && (0..m.sessions)
                                .any(|i| pass.targets[i] && s.workers[i].life == Life::Moved)
                    })
                },
            ),
            Property::sometimes(
                "a_rejected_install_is_remembered",
                |m: &Delivery, s: &State| (0..m.sessions).any(|i| s.daemon.rejection[i].is_some()),
            ),
            Property::sometimes("an_unreadable_login_is_read", |_, s: &State| {
                s.daemon.published.is_some_and(|reading| reading.error)
            }),
            Property::sometimes("two_passes_run_at_once", |_, s: &State| {
                s.daemon.passes.iter().flatten().count() == 2
            }),
            Property::sometimes("a_refusal_is_recorded", |_, s: &State| {
                s.daemon.refusal.is_some()
            }),
            Property::sometimes(
                "a_worker_retries_its_failed_turn",
                |m: &Delivery, s: &State| (0..m.sessions).any(|i| s.workers[i].retried > 0),
            ),
            Property::sometimes(
                "a_child_waits_for_its_workers_retry",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).any(|i| m.verdict(s, i) == Some(LoginFailureVerdict::RetryOwed))
                },
            ),
            Property::sometimes(
                "a_child_is_released_after_a_renewal",
                |m: &Delivery, s: &State| {
                    (0..m.sessions).any(|i| m.verdict(s, i) == Some(LoginFailureVerdict::Renewed))
                },
            ),
        ]
    }
}

impl Delivery {
    /// The fault witnesses this scenario must reach, derived from what it can
    /// do: both crashes, a lost reply for each kind of request it can send, and
    /// a lost refusal for each kind that can be refused.
    fn fault_witnesses(&self) -> Vec<&'static str> {
        let b = &self.budget;
        let mut witnesses = vec![
            "daemon_crash_fired",
            "worker_crash_fired",
            "reply_lost_state",
        ];
        // A push is needed when a session can hold less than the profile: a
        // renewal, a wake from park, or a copy that starts behind.
        let pushes = b.renew > 0
            || self.renewing
            || (0..self.sessions).any(|i| self.held[i] != desired(self.kind, self.canon));
        if pushes {
            witnesses.push("reply_lost_install");
        }
        let pulls = b.refresh > 0;
        if pulls {
            witnesses.push("reply_lost_read");
        }
        if b.refuse > 0 {
            witnesses.push("refusal_lost_state");
            if pushes {
                witnesses.push("refusal_lost_install");
            }
            if pulls {
                witnesses.push("refusal_lost_read");
            }
        }
        witnesses
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn run(model: Delivery) -> impl Checker<Delivery> {
        model.checker().threads(1).spawn_bfs().join()
    }

    /// Properties that production does not satisfy yet; each has a known-defect
    /// test below.
    const KNOWN_DEFECTS: &[&str] =
        &["a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view"];

    /// The reachability witnesses a scenario must reach, besides its faults.
    fn required_witnesses(name: &str) -> &'static [&'static str] {
        match name {
            "renewal" => &[
                "a_push_is_confirmed_by_the_worker",
                "a_deferred_delivery_is_woken",
            ],
            "lifecycle" => &["admission_defers_a_lifecycle_session"],
            "failure" => &[
                "a_worker_retries_its_failed_turn",
                "a_child_waits_for_its_workers_retry",
                "a_child_is_released_after_a_renewal",
            ],
            "refusal" => &["a_refusal_is_recorded"],
            "evidence" => &[],
            "profile_move" => &[],
            "pull" => &["a_pulled_login_is_adopted"],
            "race" => &[],
            "overlap" => &["two_passes_run_at_once"],
            "stale_pass" => &["a_pass_outlives_its_sessions_profile"],
            "mismatch" => &[
                "a_rejected_install_is_remembered",
                "an_unreadable_login_is_read",
            ],
            "configure" => &["a_worker_retries_its_failed_turn"],
            "lagging" => &["a_rejected_install_is_remembered"],
            "returning_rejection" => &["a_rejected_install_is_remembered"],
            "returning_in_flight" => &["a_rejected_install_is_remembered"],
            "lagging_membership" => &[],
            _ => &[],
        }
    }

    fn check_scenario(name: &str, scenario: Scenario) {
        let started = std::time::Instant::now();
        let model = scenario(Mutant::None);
        crate::model_check::assert_acyclic(&model);
        let properties = model.properties();
        let faults = model.fault_witnesses();
        let checker = run(model);
        for property in properties {
            if matches!(property.expectation, stateright::Expectation::Always)
                && !KNOWN_DEFECTS.contains(&property.name)
                && let Some(path) = checker.discovery(property.name)
            {
                panic!(
                    "scenario {name}: {} fails:\n{:?}\nfinal state: {:?}",
                    property.name,
                    path.clone().into_actions(),
                    path.last_state()
                );
            }
        }
        for witness in faults.iter().chain(required_witnesses(name)) {
            assert!(
                checker.discovery(witness).is_some(),
                "scenario {name} never reaches {witness}"
            );
        }
        println!(
            "{name}: {} states, {} unique, {:?}; witnesses {:?} and {:?}",
            checker.state_count(),
            checker.unique_state_count(),
            started.elapsed(),
            faults,
            required_witnesses(name)
        );
    }

    #[test]
    fn login_delivery_machine_renewal_scenario() {
        check_scenario("renewal", Delivery::renewal);
    }

    #[test]
    fn login_delivery_machine_lifecycle_scenario() {
        check_scenario("lifecycle", Delivery::lifecycle);
    }

    #[test]
    fn login_delivery_machine_fanout_scenario() {
        check_scenario("fanout", Delivery::fanout);
    }

    #[test]
    fn login_delivery_machine_fanout_second_scenario() {
        check_scenario("fanout_second", Delivery::fanout_second);
    }

    #[test]
    fn login_delivery_machine_withdrawal_scenario() {
        check_scenario("withdrawal", Delivery::withdrawal);
    }

    #[test]
    fn login_delivery_machine_race_scenario() {
        check_scenario("race", Delivery::race);
    }

    #[test]
    fn login_delivery_machine_return_unreadable_scenario() {
        check_scenario("return_unreadable", Delivery::return_unreadable);
    }

    #[test]
    fn login_delivery_machine_lagging_scenario() {
        check_scenario("lagging", Delivery::lagging);
    }

    #[test]
    fn login_delivery_machine_returning_in_flight_scenario() {
        check_scenario("returning_in_flight", Delivery::returning_in_flight);
    }

    #[test]
    fn login_delivery_machine_lagging_membership_scenario() {
        check_scenario("lagging_membership", Delivery::lagging_membership);
    }

    #[test]
    fn login_delivery_machine_returning_rejection_scenario() {
        check_scenario("returning_rejection", Delivery::returning_rejection);
    }

    #[test]
    fn login_delivery_machine_mismatch_scenario() {
        check_scenario("mismatch", Delivery::mismatch);
    }

    #[test]
    fn login_delivery_machine_stale_pass_scenario() {
        check_scenario("stale_pass", Delivery::stale_pass);
    }

    #[test]
    fn login_delivery_machine_overlap_scenario() {
        check_scenario("overlap", Delivery::overlap);
    }

    #[test]
    fn login_delivery_machine_configure_scenario() {
        check_scenario("configure", Delivery::configure);
    }

    #[test]
    fn login_delivery_machine_evidence_scenario() {
        check_scenario("evidence", Delivery::evidence);
    }

    #[test]
    fn login_delivery_machine_profile_move_scenario() {
        check_scenario("profile_move", Delivery::profile_move);
    }

    #[test]
    fn login_delivery_machine_failure_scenario() {
        check_scenario("failure", Delivery::failure);
    }

    #[test]
    fn login_delivery_machine_refusal_scenario() {
        check_scenario("refusal", Delivery::refusal);
    }

    #[test]
    fn login_delivery_machine_pull_scenario() {
        check_scenario("pull", Delivery::pull);
    }

    /// Deeper bounds: both sessions may fail, lease and be refused, with the
    /// faults of the base run. Explores up to a cap and checks every property
    /// on what it reached.
    #[test]
    #[ignore = "deeper bounds; run with --ignored"]
    fn login_delivery_machine_deep() {
        let mut model = Delivery::fanout(Mutant::None);
        model.faulty = 2;
        model.budget.leases = 1;
        model.budget.refuse = 1;
        let properties = model.properties();
        let checker = model
            .checker()
            .threads(4)
            .target_state_count(5_000_000)
            .spawn_bfs()
            .join();
        for property in properties {
            if matches!(property.expectation, stateright::Expectation::Always)
                && !KNOWN_DEFECTS.contains(&property.name)
            {
                checker.assert_no_discovery(property.name);
            }
        }
        println!(
            "deep: {} states, {} unique",
            checker.state_count(),
            checker.unique_state_count()
        );
    }

    /// No scenario or test can turn a fault off: the model refuses to start.
    #[test]
    #[should_panic(expected = "may not disable a fault")]
    fn login_delivery_machine_refuses_a_model_with_a_fault_off() {
        let mut model = Delivery::renewal(Mutant::None);
        model.budget.lost = 0;
        let _ = model.init_states();
    }

    /// One mutant per catalogued defect that a pure decision can express. Each
    /// runs on the smallest scenario that shows it, stops at the first
    /// counterexample, and the property it breaks is the one the defect's fix
    /// protects. The macro makes one test per mutant, and the list the
    /// enforcement test reads.
    macro_rules! mutants {
        ($($name:ident: ($mutant:expr, $scenario:expr, $property:expr),)*) => {
            const MUTANTS: &[(Mutant, &str, &str)] = &[$(($mutant, $scenario, $property)),*];
            $(
                #[test]
                fn $name() {
                    check_mutant($mutant, $scenario, $property);
                }
            )*
        };
    }

    mutants! {
        login_delivery_machine_mutant_admission_ignores_lifecycle: (Mutant::AdmissionIgnoresLifecycle, "lifecycle", "no_request_to_an_unavailable_session"),
        login_delivery_machine_mutant_lifecycle_skips_connection_wait: (Mutant::LifecycleSkipsConnectionWait, "lifecycle", "no_request_to_an_unavailable_session"),
        login_delivery_machine_mutant_no_wake_on_release: (Mutant::NoWakeOnRelease, "renewal", "a_deferred_delivery_is_woken_when_the_connection_frees"),
        login_delivery_machine_mutant_wake_keeps_stale_login: (Mutant::WakeKeepsStaleLogin, "lifecycle", "a_woken_worker_holds_the_current_login"),
        login_delivery_machine_mutant_conclude_on_push: (Mutant::ConcludeOnPush, "renewal", "confirmation_comes_from_the_worker"),
        login_delivery_machine_mutant_registration_ignores_view: (Mutant::RegistrationIgnoresView, "renewal", "a_delivery_ends"),
        login_delivery_machine_mutant_failed_delivery_stays_pending: (Mutant::FailedDeliveryStaysPending, "renewal", "a_delivery_ends"),
        login_delivery_machine_mutant_no_view_means_no_publication: (Mutant::NoViewMeansNoPublication, "failure", "a_connected_worker_without_a_view_holds_the_child"),
        login_delivery_machine_mutant_stale_reread_session: (Mutant::StaleRereadSession, "race", "a_job_settles_without_looping"),
        login_delivery_machine_mutant_desired_keeps_refresh_token: (Mutant::DesiredKeepsRefreshToken, "renewal", "no_claude_copy_carries_a_refresh_token"),
        login_delivery_machine_mutant_other_profile_view_ignored: (Mutant::OtherProfileViewIgnored, "profile_move", "a_moved_childs_wait_ends"),
        login_delivery_machine_mutant_unreadable_does_not_register: (Mutant::UnreadableDoesNotRegister, "return_unreadable", "a_delivery_ends"),
        login_delivery_machine_mutant_pass_reads_newer_publication: (Mutant::PassReadsNewerPublication, "lagging", "a_rejected_install_is_not_sent_again"),
        login_delivery_machine_mutant_unreadable_clears_mismatch: (Mutant::UnreadableClearsMismatch, "mismatch", "a_rejected_install_is_not_sent_again"),
        login_delivery_machine_mutant_register_clears_rejection: (Mutant::RegisterClearsRejection, "returning_rejection", "a_rejected_install_is_not_sent_again"),
        login_delivery_machine_mutant_evidence_needs_generation: (Mutant::EvidenceNeedsGeneration, "returning_in_flight", "a_rejected_install_is_not_sent_again"),
        login_delivery_machine_mutant_empty_entry_skips_the_rule: (Mutant::EmptyEntrySkipsTheRule, "stale_pass", "a_pass_registers_nothing_for_a_target_the_session_has_left"),
        login_delivery_machine_mutant_settle_unconditionally: (Mutant::SettleUnconditionally, "stale_pass", "a_pass_registers_nothing_for_a_target_the_session_has_left"),
        login_delivery_machine_mutant_skip_without_settling: (Mutant::SkipWithoutSettling, "profile_move", "a_moved_childs_wait_ends"),
        login_delivery_machine_mutant_pinned_login_delivered: (Mutant::PinnedLoginDelivered, "overlap", "a_refusal_is_never_of_a_replaced_login"),
        login_delivery_machine_mutant_pass_reuses_stale_reading: (Mutant::PassReusesStaleReading, "renewal", "sessions_hold_the_newest_login_or_report_a_failure"),
        login_delivery_machine_mutant_worker_installs_unconditionally: (Mutant::WorkerInstallsUnconditionally, "race", "a_push_never_regresses_a_worker"),
        login_delivery_machine_mutant_failed_token_judged_current: (Mutant::FailedTokenJudgedCurrent, "failure", "a_refusal_has_locked_evidence_of_the_failed_token"),
        login_delivery_machine_mutant_unlocked_evidence_accepted: (Mutant::UnlockedEvidenceAccepted, "evidence", "a_refusal_has_locked_evidence_of_the_failed_token"),
        login_delivery_machine_mutant_shared_evidence_slot: (Mutant::SharedEvidenceSlot, "refusal", "a_refusal_has_locked_evidence_of_the_failed_token"),
        login_delivery_machine_mutant_retry_only_on_install: (Mutant::RetryOnlyOnInstall, "failure", "a_worker_that_owes_a_retry_retries"),
        login_delivery_machine_mutant_withdrawal_before_prompt_blocks_retry: (Mutant::WithdrawalBeforePromptBlocksRetry, "configure", "a_worker_that_owes_a_retry_retries"),
        login_delivery_machine_mutant_restart_counts_as_newer_input: (Mutant::RestartCountsAsNewerInput, "failure", "a_worker_that_owes_a_retry_retries"),
        login_delivery_machine_mutant_gate_ignores_steer_hold: (Mutant::GateIgnoresSteerHold, "failure", "a_retry_waits_for_the_gate"),
        login_delivery_machine_mutant_daemon_predicts_retry: (Mutant::DaemonPredictsRetry, "withdrawal", "a_childs_wait_ends"),
        login_delivery_machine_mutant_view_fields_recorded_separately: (Mutant::ViewFieldsRecordedSeparately, "failure", "a_childs_wait_ends"),
        login_delivery_machine_mutant_publish_intent_only_when_gate_open: (Mutant::PublishIntentOnlyWhenGateOpen, "failure", "a_child_is_held_while_its_worker_owes_the_retry"),
        login_delivery_machine_mutant_retry_owed_ignored: (Mutant::RetryOwedIgnored, "failure", "a_child_is_held_while_its_worker_owes_the_retry"),
    }

    fn scenario_named(name: &str) -> Scenario {
        match name {
            "renewal" => Delivery::renewal,
            "fanout" => Delivery::fanout,
            "fanout_second" => Delivery::fanout_second,
            "lifecycle" => Delivery::lifecycle,
            "failure" => Delivery::failure,
            "refusal" => Delivery::refusal,
            "overlap" => Delivery::overlap,
            "stale_pass" => Delivery::stale_pass,
            "mismatch" => Delivery::mismatch,
            "returning_rejection" => Delivery::returning_rejection,
            "returning_in_flight" => Delivery::returning_in_flight,
            "lagging_membership" => Delivery::lagging_membership,
            "return_unreadable" => Delivery::return_unreadable,
            "lagging" => Delivery::lagging,
            "withdrawal" => Delivery::withdrawal,
            "configure" => Delivery::configure,
            "pull" => Delivery::pull,
            "race" => Delivery::race,
            "evidence" => Delivery::evidence,
            "profile_move" => Delivery::profile_move,
            other => panic!("no scenario {other}"),
        }
    }

    fn check_mutant(mutant: Mutant, scenario: &str, property: &'static str) {
        let started = std::time::Instant::now();
        let checker = scenario_named(scenario)(mutant)
            .checker()
            .threads(1)
            .finish_when(stateright::HasDiscoveries::AnyOf([property].into()))
            .spawn_bfs()
            .join();
        println!(
            "{mutant:?} -> {property} ({scenario}, {:?}): {:?}",
            started.elapsed(),
            checker.assert_any_discovery(property).into_actions()
        );
    }

    /// 1b0779596: with no refusal ever concluded, the registry never records
    /// one. The property is a reachability witness, so the mutant makes it
    /// unreachable.
    #[test]
    fn login_delivery_machine_no_refusal_concluded_mutant() {
        run(Delivery::refusal(Mutant::NoRefusalConcluded))
            .assert_no_discovery("a_refusal_is_recorded");
        let _ = run(Delivery::refusal(Mutant::None)).assert_any_discovery("a_refusal_is_recorded");
    }

    /// Properties no mutant can break through a production decision, with the
    /// reason.
    const NO_MUTANT: &[(&str, &str)] = &[];

    /// Mutants listed above, by the property each breaks.
    #[test]
    fn login_delivery_machine_every_property_has_a_mutant_a_known_defect_or_a_reason() {
        let covered = |name: &str| MUTANTS.iter().any(|(_, _, property)| *property == name);
        for property in Delivery::renewal(Mutant::None).properties() {
            if matches!(property.expectation, stateright::Expectation::Sometimes) {
                continue;
            }
            let name = property.name;
            assert!(
                covered(name)
                    || KNOWN_DEFECTS.contains(&name)
                    || NO_MUTANT.iter().any(|(listed, _)| *listed == name),
                "property {name} has no mutant, known defect or listed reason"
            );
        }
    }

    // #1838, a known limit: any failed step of a delivery (a lost or refused
    // reply, a dead connection) concludes the delivery as "not delivered", but
    // the worker may already hold the renewed login, and its view lags until
    // its next publication. In that window the parent reads `Unrefused` for a
    // child whose worker will retry the turn itself, and is told to continue
    // it. The window closes at the worker's next publication.
    #[test]
    fn login_delivery_machine_known_defect_a_failed_delivery_releases_the_child() {
        let model = Delivery::failure(Mutant::None);
        println!(
            "failed delivery releases the child: {:?}",
            run(model)
                .assert_any_discovery(
                    "a_child_is_held_while_its_worker_owes_the_retry_whatever_its_view"
                )
                .into_actions()
        );
    }
}
