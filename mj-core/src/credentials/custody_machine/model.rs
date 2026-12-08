//! Bounded model of where a session's login lives and how a grant survives
//! the end of its staged home, run under every ordering of daemon crashes,
//! worker crashes, lost replies, harness refreshes, stop paths, an in-place
//! Move with its reload write-ahead log, and the daemon's drain of retired
//! receipts.
//!
//! A *grant* is `(owner profile, generation)`; a higher generation is
//! fresher, and each refresh issues the next one (the rotating refresh token:
//! older generations are spent). The invariant that carries most of the
//! model is `newest_grant_is_held`: the newest grant ever issued for a
//! profile is always held by something durable, namely the profile's own
//! login, a staged copy, or a receipt the daemon has authority to adopt.
//!
//! Every decision the production code makes with the pure functions of
//! [`super`] is made here with the same functions: `login_custody`,
//! `harvest_decision`, `authorize`, `receipt_plan`, `page_advances`,
//! `ScanEnd::proves_absence`, `restore_plan`, `ack_plan` and `reconcile`. The
//! Move's phase is the real [`MovePhase`]. Mutants replace one decision with
//! the defect a past fix removed.
//!
//! Environment assumptions are parameters: [`Write`] says whether a harness
//! that refreshes through a link keeps the link (Codex 0.170.0 resolves the
//! link and renames onto its target; see
//! `.agents/docs/login-model/codex-auth-behaviour.md`).
//!
//! Not modelled, and why: G6-1 to G6-5, G6-8 to G6-10, G7-8, G7-9 and G9-1/2
//! depend on a filesystem, Keychain, SSH script or SQLite fixture and are
//! covered there; the equal-freshness tie of `restore_plan` needs two byte
//! strings per generation and is one branch of that function; G7-5's process
//! group confirmation is the worker's own and is the `Reap` step here.
use super::*;
use crate::config::HarnessKind;
use crate::credentials::{CredentialSnapshot, SyncAction, credential_fingerprint, reconcile};
use crate::state::MovePhase;
use stateright::{Checker, Model, Property};

const A: u8 = 0;
const B: u8 = 1;
/// Receipt and row slots: two earlier Moves and this one.
const OPS: usize = 3;
const MOVE_ID: u8 = 2;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    /// d2dd84dfd (#1698): capture after the overlay replaced the home.
    CaptureAfterOverlay,
    /// d2dd84dfd (#1699): only Codex copies are captured.
    CaptureOnlyCodex,
    /// d2dd84dfd: the source bridge is read before it is reaped.
    CaptureBeforeReap,
    /// 1d2e6a6cc: recovery captures again, from a partly promoted home.
    RecaptureOnRollForward,
    /// a19b9a018 (#1633): the park does not harvest.
    ParkSkipsHarvest,
    /// e2c147489 (#1638): the pull ignores which profile the home names.
    HarvestIgnoresOwnership,
    /// e2c147489 (#1638): a Move stages the destination into the live home
    /// before the worker admits the restart.
    StageBeforeAdmission,
    /// 4dab0fc61 (#1638): sync ignores the in-place Move fence.
    SyncIgnoresFence,
    /// aa5a55bad: a credential install lands during the reload hold.
    InstallIgnoresHold,
    /// 1a18fa0c3: acknowledgement deletes whatever receipt is there.
    AckUnconditional,
    /// 1a18fa0c3: a backlog larger than a page is read as one page.
    SinglePageScan,
    /// 1a18fa0c3: a scan that could not list is read as a complete one.
    PruneOnDeferredScan,
    /// 1a18fa0c3: pruning goes on after an acknowledgement failed.
    PruneAfterRpcFailure,
    /// 1a18fa0c3: restoration writes through a link.
    RestoreFollowsLink,
    /// 1a18fa0c3: restoration replaces a newer destination.
    RestoreOverNewer,
    /// d8d8a3ab2 (#1698-#1700): the receipt's own identity authorizes it.
    AuthorizeByWorkerIdentity,
    /// The daemon's row is cleared before the acknowledgement.
    ClearRowBeforeAck,
    /// d8d8a3ab2: a row is pruned while its Move is still active.
    PruneIgnoresMoveActive,
    /// 4d9935b5b (#1322): the pull's scheme comes from a second, stale source.
    SkipFromSecondSource,
    /// 118d1468d / 4b4e1e27c: an inline-key provider counts as a native login.
    InlineKeyIsNativeLogin,
    /// 2887e7e71 / 039633bb6: custody is read from the harness, not the file.
    CustodyIgnoresObservation,
    /// An earlier observation of a link overrides a fresh read of a regular
    /// file (the OR of the two, as the sync's skip rule had it).
    StaleObservationOverrides,
    /// 039633bb6: a push is written through a link.
    WriteThroughLink,
    /// c71a01253 (#1632): a profile with no login file is eligible.
    EligibleWithoutFile,
    /// 997ff2490: an absent login file is read as a ChatGPT login.
    AbsentLoginIsChatGpt,
}

/// The Move's phase. The real [`MovePhase`] decides whether it is active;
/// this copy exists because the real one is not `Hash`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Mv {
    Capturing,
    DestinationStarting,
    DestinationOwns,
    Completed,
    Failed,
}

impl Mv {
    fn real(self) -> MovePhase {
        match self {
            Self::Capturing => MovePhase::Capturing,
            Self::DestinationStarting => MovePhase::DestinationStarting,
            Self::DestinationOwns => MovePhase::DestinationOwns,
            Self::Completed => MovePhase::Completed,
            Self::Failed => MovePhase::Failed,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Login {
    Absent,
    Copy { owner: u8, rot: u8 },
    Link { to: u8 },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Home {
    login: Login,
    /// The profile `ownership.json` names.
    ownership: u8,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Reload {
    Idle,
    /// The restart request landed; the source bridge still runs.
    Arrived,
    /// The bridge group has exited.
    Reaped,
    /// The receipt is written (or removed); the write-ahead log is not.
    Captured,
    /// The log is durable; step `k` of the replay comes next.
    Applying(u8),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Receipt {
    owner: u8,
    rot: u8,
    /// Not made by a Move of this daemon: no row authorizes it.
    foreign: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Candidate {
    dest: u8,
    /// The destination profile's login as staged.
    rot: u8,
    link: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct Worker {
    alive: bool,
    /// The harness process that may rewrite the login.
    writer: bool,
    wal: bool,
    candidate: Option<Candidate>,
    reload: Reload,
    receipts: [Option<Receipt>; OPS],
    /// Credential requests are refused: a reload holds the home.
    held: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Conn {
    Drain = 0,
    Sync = 1,
    Harvest = 2,
    Move = 3,
}

const CONNS: [Conn; 4] = [Conn::Drain, Conn::Sync, Conn::Harvest, Conn::Move];

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Kind {
    ReadPage = 0,
    Ack = 1,
    ReadCopy = 2,
    Install = 3,
    HarvestRead = 4,
    Restart = 5,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Reply {
    Page {
        item: Option<(u8, Receipt)>,
        more: bool,
        deferred: bool,
    },
    Copy(Option<(u8, u8)>),
    Done,
    Refused,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Flight {
    kind: Kind,
    reply: Reply,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum DrainPh {
    Idle,
    Reading,
    /// The receipt is adopted; the acknowledgement is not sent yet.
    Adopted {
        id: u8,
        receipt: Receipt,
        more: bool,
    },
    Acking {
        id: u8,
        more: bool,
    },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Drain {
    ph: DrainPh,
    cursor: Option<u8>,
    seen: u8,
    deferred: bool,
    rpc_failed: bool,
}

const IDLE_DRAIN: Drain = Drain {
    ph: DrainPh::Idle,
    cursor: None,
    seen: 0,
    deferred: false,
    rpc_failed: false,
};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum SyncPh {
    Idle,
    Reading,
    Decide(Option<(u8, u8)>),
    PushSent(u8),
    PushReplying,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum StopPh {
    Idle,
    Requested,
    WriterGone,
    Reading,
    Read(Option<(u8, u8)>),
    Harvested,
    Finished,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Stop {
    path: Option<StopPath>,
    ph: StopPh,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct Budget {
    crash: u8,
    worker_crash: u8,
    lost: u8,
    refresh: u8,
    syncs: u8,
    stops: u8,
    moves: u8,
    drains: u8,
    busy: u8,
    picks: u8,
}

// Ghost flags: a set bit is a violation and is never cleared.
const G_WRITE_THROUGH: u32 = 1 << 0;
const G_SKIPPED_COPY: u32 = 1 << 1;
const G_PULL_ACROSS: u32 = 1 << 2;
const G_HARVEST_ACROSS: u32 = 1 << 3;
const G_RECEIPT_EARLY: u32 = 1 << 4;
const G_ROW_EARLY: u32 = 1 << 5;
const G_UNAUTHORIZED: u32 = 1 << 6;
const G_INSTALL_HELD: u32 = 1 << 7;
const G_LIVE_WRITER: u32 = 1 << 8;
const G_NON_LOGIN_PULL: u32 = 1 << 9;
const G_LOGINLESS_PICK: u32 = 1 << 10;
const G_RESTORE_LINK: u32 = 1 << 11;
const G_RESTORE_DOWNGRADE: u32 = 1 << 12;
const G_PRUNED_LIVE: u32 = 1 << 13;
const G_KEY_STRIPPED: u32 = 1 << 14;

// Witness bits: reachability marks.
const W_DAEMON_CRASH: u32 = 1 << 0;
const W_WORKER_CRASH: u32 = 1 << 1;
const W_CRASH_DRAINING: u32 = 1 << 2;
const W_CRASH_PAGING: u32 = 1 << 3;
const W_CUT_ARRIVED: u32 = 1 << 4;
const W_CUT_REAPED: u32 = 1 << 5;
const W_CUT_CAPTURED: u32 = 1 << 6;
/// Plus the step: `W_CUT_APPLY << k` for `Applying(k)`, `k` in `0..=5`.
const W_CUT_APPLY: u32 = 1 << 7;
const W_REFRESHED: u32 = 1 << 14;
const W_HARVEST_ADOPTS: u32 = 1 << 15;
const W_STOP_REMOVES: u32 = 1 << 16;
const W_RECEIPT_ADOPTED: u32 = 1 << 17;
const W_ROW_PRUNED: u32 = 1 << 18;
const W_PAGED: u32 = 1 << 19;
const W_RELOAD_DONE: u32 = 1 << 20;
const W_PULLED: u32 = 1 << 21;
const W_PUSHED: u32 = 1 << 22;
const W_RESTORED: u32 = 1 << 23;
const W_LINK_REPLACED: u32 = 1 << 24;
const W_PICKED: u32 = 1 << 25;
const W_MOVE_REFUSED: u32 = 1 << 26;
const W_RESTAGED: u32 = 1 << 27;
const W_ROW_CLEARED: u32 = 1 << 28;

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    exists: [bool; 2],
    pgen: [u8; 2],
    /// The newest generation ever issued for each profile.
    hw: [u8; 2],
    home: Option<Home>,
    worker: Worker,
    rows: [Option<u8>; OPS],
    /// The Move's real phase.
    mv: Option<Mv>,
    dest: u8,
    /// The profile the session record names.
    sess: u8,
    drain: Drain,
    sync: SyncPh,
    stop: Stop,
    flights: [Option<Flight>; 4],
    /// What the daemon first saw of the staged login (the probe a remote target is judged by, and `StaleObservationOverrides`).
    observed: Option<Login>,
    budget: Budget,
    ghost: u32,
    witness: u32,
    /// Bit `kind * 2 + refused`: a reply of that kind was lost.
    lost: u16,
    /// A harvest read failed on a path that went on: reported, not silent.
    excused: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Action {
    Refresh,
    DaemonCrash,
    WorkerCrash,
    WorkerRecover,
    Deliver(Conn),
    Lose(Conn),
    SyncStart,
    SyncDecide,
    PushArrive,
    StopBegin(StopPath),
    StopWorker,
    HarvestSend,
    HarvestApply,
    StopFinish,
    MoveBegin,
    MoveRestart,
    MoveRestartBusy,
    MoveFail,
    MoveFinish,
    Reap,
    Capture,
    WriteWal,
    Apply,
    DrainStart,
    DrainAckSend,
    Pick,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Write {
    ResolveThenRename,
    PlainRename,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Provider {
    /// The profile's own login file.
    Native,
    /// An inline API key in the harness configuration.
    InlineKey,
}

#[derive(Clone)]
struct Custodian {
    mutant: Mutant,
    kind: HarnessKind,
    target: TargetKind,
    write: Write,
    provider: Provider,
    /// The harvest table: production's, or the proposed fix (every path).
    harvest_everywhere: bool,
    /// The fix also reads whether a reload log is pending.
    reads_reload_log: bool,
    paths: Vec<StopPath>,
    /// The worker's reload as separate steps, or as one.
    reload: bool,
    drain: bool,
    sync: bool,
    pick: bool,
    /// Credential jobs are not serialized with the Move's restart. In
    /// production the session actor serializes them: a job holds the
    /// connection, and the Move's lease waits for it.
    unserialized_jobs: bool,
    /// A launch with the key the target supplies (G8-3), or without.
    supplies_key: bool,
    init: State,
}

type Scenario = fn(Mutant) -> Custodian;

fn grant_bytes(owner: u8, rot: u8) -> Vec<u8> {
    format!(
        r#"{{"last_refresh":"2026-12-01T00:00:{rot:02}Z","owner":{owner},"tokens":{{"refresh_token":"r{owner}{rot}"}}}}"#
    )
    .into_bytes()
}

fn snapshot(grant: Option<(u8, u8)>) -> CredentialSnapshot {
    match grant {
        Some((owner, rot)) if rot > 0 => {
            CredentialSnapshot::of(HarnessKind::Codex, &grant_bytes(owner, rot))
        }
        _ => CredentialSnapshot::absent(),
    }
}

fn profile_file(profile: u8) -> PathBuf {
    PathBuf::from(format!("/profiles/{profile}/auth.json"))
}

fn observe(login: Login) -> LinkObservation {
    match login {
        Login::Absent => LinkObservation::Absent,
        Login::Copy { .. } => LinkObservation::Regular,
        Login::Link { to } => LinkObservation::Link {
            points_at: Some(profile_file(to)),
        },
    }
}

fn row_authorizes(rows: &[Option<u8>; OPS], id: u8, owner: u8, harness: HarnessKind) -> bool {
    let pending: Vec<PendingRetiredLogin> = rows
        .iter()
        .enumerate()
        .filter_map(|(op, row)| {
            row.map(|owner| PendingRetiredLogin {
                operation_id: format!("op{op}"),
                source_profile_id: format!("p{owner}"),
                harness_kind: harness,
                store_id: "store".into(),
            })
        })
        .collect();
    authorize(
        &ReceiptIdentity {
            operation_id: &format!("op{id}"),
            profile_id: &format!("p{owner}"),
            harness,
            store_id: "store",
        },
        &pending,
    )
    .is_some()
}

fn receipt_fingerprint(receipt: &Receipt) -> String {
    credential_fingerprint(&grant_bytes(receipt.owner, receipt.rot))
}

/// `install_if_newer` into a profile's login.
fn adopt_into(state: &mut State, profile: u8, rot: u8) -> bool {
    let current =
        (state.pgen[profile as usize] > 0).then_some((profile, state.pgen[profile as usize]));
    if reconcile(&snapshot(current), &snapshot(Some((profile, rot)))) == SyncAction::Pull {
        state.pgen[profile as usize] = rot;
        true
    } else {
        false
    }
}

fn copy_of(home: Home) -> Option<(u8, u8)> {
    match home.login {
        Login::Copy { owner, rot } => Some((owner, rot)),
        _ => None,
    }
}

fn base_state() -> State {
    State {
        exists: [true, true],
        pgen: [1, 1],
        hw: [1, 1],
        home: Some(Home {
            login: Login::Copy { owner: A, rot: 1 },
            ownership: A,
        }),
        worker: Worker {
            alive: true,
            writer: true,
            wal: false,
            candidate: None,
            reload: Reload::Idle,
            receipts: [None; OPS],
            held: false,
        },
        rows: [None; OPS],
        mv: None,
        dest: B,
        sess: A,
        drain: IDLE_DRAIN,
        sync: SyncPh::Idle,
        stop: Stop {
            path: None,
            ph: StopPh::Idle,
        },
        flights: [None; 4],
        observed: None,
        budget: Budget {
            crash: 1,
            worker_crash: 1,
            lost: 1,
            refresh: 0,
            syncs: 0,
            stops: 0,
            moves: 0,
            drains: 0,
            busy: 0,
            picks: 0,
        },
        ghost: 0,
        witness: 0,
        lost: 0,
        excused: false,
    }
}

impl Custodian {
    fn new(mutant: Mutant, init: State, kind: HarnessKind, target: TargetKind) -> Self {
        Self {
            mutant,
            kind,
            target,
            write: Write::ResolveThenRename,
            provider: Provider::Native,
            harvest_everywhere: false,
            reads_reload_log: false,
            paths: Vec::new(),
            reload: false,
            drain: false,
            sync: false,
            pick: false,
            unserialized_jobs: false,
            supplies_key: false,
            init,
        }
    }

    // ---- the scenarios -------------------------------------------------

    /// Every stop path over a copy a harness refreshes: the harvest, its
    /// crashes and lost replies, and the harvest gap.
    fn stop(mutant: Mutant) -> Self {
        let mut init = base_state();
        // The profile is ahead of the copy, so a push is possible too.
        init.pgen = [2, 1];
        init.hw = [2, 1];
        init.budget.refresh = 1;
        init.budget.syncs = 1;
        init.budget.stops = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Kimi, TargetKind::Other);
        model.sync = true;
        model.paths = StopPath::ALL
            .into_iter()
            .filter(|path| *path != StopPath::InPlaceMove)
            .collect();
        model
    }

    /// The same, with the harvest on every path, as the fix would have it.
    fn stop_fixed(mutant: Mutant) -> Self {
        let mut model = Self::stop(mutant);
        model.harvest_everywhere = true;
        model
    }

    /// The park alone, as production runs it.
    fn park(mutant: Mutant) -> Self {
        let mut model = Self::stop(mutant);
        model.paths = vec![StopPath::Park];
        model
    }

    /// The park of a session whose home was staged for the other profile.
    fn park_mixed(mutant: Mutant) -> Self {
        let mut model = Self::park(mutant);
        model.init.home = Some(Home {
            login: Login::Copy { owner: B, rot: 2 },
            ownership: B,
        });
        model.init.hw = [2, 2];
        model.init.pgen = [2, 2];
        model.init.budget.refresh = 0;
        model.init.budget.syncs = 0;
        model.sync = false;
        model
    }

    /// A link on this machine, a harness that renames over it, and a close.
    fn link(mutant: Mutant) -> Self {
        let mut init = base_state();
        init.home = Some(Home {
            login: Login::Link { to: A },
            ownership: A,
        });
        init.budget.refresh = 1;
        init.budget.syncs = 2;
        init.budget.stops = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Codex, TargetKind::LocalBare);
        model.sync = true;
        model.paths = vec![StopPath::Close];
        model.write = Write::PlainRename;
        model.harvest_everywhere = true;
        model
    }

    /// A remote session whose link its probe still reports as a copy: the
    /// worker's own refusal is what stops a write through it.
    fn link_stale(mutant: Mutant) -> Self {
        let mut model = Self::link_resolving(mutant);
        model.init.pgen = [2, 1];
        model.init.hw = [2, 1];
        model.init.observed = Some(Login::Copy { owner: A, rot: 1 });
        model.init.budget.refresh = 0;
        model.init.budget.stops = 0;
        model.target = TargetKind::Other;
        model.paths = Vec::new();
        model
    }

    /// The same, for a harness that resolves the link before it renames.
    fn link_resolving(mutant: Mutant) -> Self {
        let mut model = Self::link(mutant);
        model.write = Write::ResolveThenRename;
        model
    }

    /// Sync of a session whose profile signs in some other way: it never
    /// pulls a login.
    fn scheme(mutant: Mutant) -> Self {
        let mut init = base_state();
        init.home = Some(Home {
            login: Login::Copy { owner: A, rot: 2 },
            ownership: A,
        });
        init.hw = [2, 1];
        init.budget.syncs = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Codex, TargetKind::Other);
        model.sync = true;
        model.provider = Provider::InlineKey;
        model
    }

    /// An in-place Move to another profile: the worker's reload with every
    /// log cut, the fence, a sync pass beside it, and a drain.
    fn reload_switch(mutant: Mutant) -> Self {
        let mut init = base_state();
        init.pgen = [1, 2];
        init.hw = [3, 2];
        init.home = Some(Home {
            login: Login::Copy { owner: A, rot: 3 },
            ownership: A,
        });
        init.budget.moves = 1;
        init.budget.drains = 1;
        init.budget.syncs = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Kimi, TargetKind::Other);
        model.reload = true;
        model.drain = true;
        model.sync = true;
        model
    }

    /// The same Move when the worker may refuse the restart.
    fn reload_busy(mutant: Mutant) -> Self {
        let mut model = Self::reload_switch(mutant);
        model.init.budget.busy = 1;
        model
    }

    /// The same Move for a harness whose login is a link on this machine.
    fn reload_link(mutant: Mutant) -> Self {
        let mut model = Self::reload_switch(mutant);
        model.kind = HarnessKind::Codex;
        model.target = TargetKind::LocalBare;
        model.init.home = Some(Home {
            login: Login::Link { to: A },
            ownership: A,
        });
        model.init.hw = [1, 2];
        model.init.pgen = [1, 2];
        model
    }

    /// A reload that keeps the profile: the retired grant is restored.
    fn reload_same(mutant: Mutant) -> Self {
        let mut model = Self::reload_switch(mutant);
        model.init.dest = A;
        model.init.pgen = [3, 2];
        model.init.hw = [4, 2];
        model.init.home = Some(Home {
            login: Login::Copy { owner: A, rot: 4 },
            ownership: A,
        });
        model.init.budget.syncs = 0;
        model
    }

    /// A reload to the same profile where the staged destination is already
    /// newer than the retired grant.
    fn reload_same_stale(mutant: Mutant) -> Self {
        let mut model = Self::reload_same(mutant);
        model.init.pgen = [5, 2];
        model.init.hw = [5, 2];
        model
    }

    /// A reload to the same profile for a harness that links on this machine,
    /// from a copy an earlier release staged.
    fn reload_link_same(mutant: Mutant) -> Self {
        let mut model = Self::reload_same(mutant);
        model.kind = HarnessKind::Codex;
        model.target = TargetKind::LocalBare;
        model.init.budget.syncs = 0;
        model
    }

    /// Credential jobs that nothing serializes with the Move's restart, with
    /// a receipt from an earlier Move and a refresh after an aborted reload.
    fn unserialized(mutant: Mutant) -> Self {
        let mut model = Self::reload_switch(mutant);
        model.unserialized_jobs = true;
        model.init.budget.drains = 1;
        model.init.budget.syncs = 0;
        model.init.budget.refresh = 1;
        model.init.worker.receipts[0] = Some(Receipt {
            owner: A,
            rot: 2,
            foreign: false,
        });
        model.init.rows[0] = Some(A);
        model
    }

    /// The same, where a stale credential install can arrive late.
    fn unserialized_pushing(mutant: Mutant) -> Self {
        let mut model = Self::unserialized(mutant);
        model.init.pgen = [4, 2];
        model.init.hw = [4, 2];
        model.init.home = Some(Home {
            login: Login::Copy { owner: A, rot: 2 },
            ownership: A,
        });
        model.init.worker.receipts[0] = None;
        model.init.rows[0] = None;
        model.init.budget.drains = 0;
        model.init.budget.refresh = 0;
        model.init.budget.syncs = 1;
        model.sync = true;
        model
    }

    /// A close that reaches a worker a crash left half way through a reload.
    fn stop_during_reload(mutant: Mutant) -> Self {
        let mut model = Self::reload_switch(mutant);
        model.init.budget.drains = 0;
        model.init.budget.syncs = 0;
        model.init.budget.stops = 1;
        model.paths = vec![StopPath::Close];
        model.harvest_everywhere = true;
        model.drain = false;
        model.sync = false;
        model
    }

    /// The same, with the fix reading the reload log.
    fn stop_during_reload_guarded(mutant: Mutant) -> Self {
        let mut model = Self::stop_during_reload(mutant);
        model.reads_reload_log = true;
        model
    }

    /// The daemon's drain: paging, acknowledgement, pruning and authority,
    /// with the worker's side of the Move reduced to one step.
    fn drain_scenario(mutant: Mutant) -> Self {
        let mut init = base_state();
        init.hw = [4, 1];
        init.pgen = [1, 1];
        init.home = Some(Home {
            login: Login::Copy { owner: A, rot: 4 },
            ownership: A,
        });
        // An earlier Move's receipt and row, and a receipt no row authorizes.
        init.worker.receipts[0] = Some(Receipt {
            owner: A,
            rot: 3,
            foreign: false,
        });
        init.rows[0] = Some(A);
        init.worker.receipts[1] = Some(Receipt {
            owner: B,
            rot: 5,
            foreign: true,
        });
        init.budget.drains = 2;
        init.budget.moves = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Kimi, TargetKind::Other);
        model.drain = true;
        model
    }

    /// Choosing a profile with no login file for a launch.
    fn eligibility(mutant: Mutant) -> Self {
        let mut init = base_state();
        init.home = None;
        init.budget.picks = 1;
        let mut model = Self::new(mutant, init, HarnessKind::Codex, TargetKind::Other);
        model.pick = true;
        model
    }

    /// The same when the target supplies a key.
    fn eligibility_with_key(mutant: Mutant) -> Self {
        let mut model = Self::eligibility(mutant);
        model.supplies_key = true;
        model
    }
}

// ---- helpers ------------------------------------------------------------

fn set(bits: &mut u32, bit: u32) {
    *bits |= bit;
}

impl Custodian {
    fn can_request(&self, state: &State, conn: Conn) -> bool {
        state.flights[conn as usize].is_none()
    }

    fn fenced(&self, state: &State) -> bool {
        matches!(
            state.mv,
            Some(Mv::DestinationStarting | Mv::DestinationOwns)
        )
    }

    /// The profile's scheme as production classifies it (the mutant
    /// misclassifies an inline key).
    fn scheme_now(&self) -> LoginScheme {
        match self.provider {
            Provider::InlineKey if self.mutant == Mutant::InlineKeyIsNativeLogin => {
                LoginScheme::NativeFile
            }
            _ => self.true_scheme(),
        }
    }

    /// What the profile's authentication really is.
    fn true_scheme(&self) -> LoginScheme {
        match self.provider {
            Provider::InlineKey => LoginScheme::NoFile,
            Provider::Native if self.kind.keeps_logins_in_database() => LoginScheme::NativeStore,
            Provider::Native => LoginScheme::NativeFile,
        }
    }

    /// The custody the daemon acts on: one function, fed the daemon's view.
    fn custody(&self, state: &State) -> Custody {
        let Some(home) = state.home else {
            return Custody::NotALogin;
        };
        let scheme = if self.mutant == Mutant::SkipFromSecondSource {
            // The second source still says the profile has a native login.
            LoginScheme::NativeFile
        } else {
            self.scheme_now()
        };
        let owning = profile_file(state.sess);
        // One observation per target: a local target is read now, and what the
        // daemon saw earlier never overrides it; a remote target cannot be
        // read from here, so its probe's answer is the observation.
        let fresh = observe(home.login);
        let probed = observe(state.observed.unwrap_or(home.login));
        let observation = match self.mutant {
            Mutant::CustodyIgnoresObservation => LinkObservation::ToBeStaged,
            Mutant::StaleObservationOverrides => {
                if matches!(probed, LinkObservation::Link { .. }) {
                    probed
                } else {
                    fresh
                }
            }
            _ => match self.target {
                TargetKind::LocalBare => fresh,
                TargetKind::Other => probed,
            },
        };
        login_custody(self.kind, true, self.target, scheme, &observation, &owning)
    }

    /// What the home really is, whatever the daemon believes.
    fn true_custody(&self, state: &State) -> Custody {
        let Some(home) = state.home else {
            return Custody::NotALogin;
        };
        login_custody(
            self.kind,
            true,
            self.target,
            self.true_scheme(),
            &observe(home.login),
            &profile_file(state.sess),
        )
    }

    fn calls_harvest(&self, path: StopPath) -> bool {
        match (self.mutant, path) {
            (Mutant::ParkSkipsHarvest, StopPath::Park) => false,
            _ => self.harvest_everywhere || path.calls_harvest(),
        }
    }

    /// The worker's answer to a page request.
    fn page(&self, state: &State, cursor: Option<u8>) -> Reply {
        if state.worker.wal {
            return Reply::Page {
                item: None,
                more: false,
                deferred: true,
            };
        }
        let mut listed = state
            .worker
            .receipts
            .iter()
            .enumerate()
            .filter_map(|(id, receipt)| receipt.map(|receipt| (id as u8, receipt)))
            .filter(|(id, _)| cursor.is_none_or(|cursor| *id > cursor));
        let first = listed.next();
        let more = listed.next().is_some();
        Reply::Page {
            item: first,
            more,
            deferred: false,
        }
    }

    fn lose_bit(kind: Kind, reply: Reply) -> u16 {
        1 << (kind as u16 * 2 + u16::from(matches!(reply, Reply::Refused)))
    }

    /// The worker's side of an acknowledgement, decided on arrival.
    fn ack_effect(&self, s: &mut State, id: u8, listed: &Receipt) -> Reply {
        let held = s.worker.receipts[id as usize];
        let fingerprint = held.as_ref().map(receipt_fingerprint);
        let expected = receipt_fingerprint(listed);
        let held_view = match &fingerprint {
            None => Held::Nothing,
            Some(fingerprint) => Held::Login(fingerprint),
        };
        let mut plan = ack_plan(s.worker.wal, held_view, &expected);
        if plan == Ack::RefuseChanged && self.mutant == Mutant::AckUnconditional {
            plan = Ack::Delete;
        }
        match plan {
            Ack::RefuseReloadCommitting | Ack::RefuseChanged => Reply::Refused,
            Ack::AlreadyGone => Reply::Done,
            Ack::Delete => {
                if let Some(held) = held
                    && s.exists[held.owner as usize]
                    && s.pgen[held.owner as usize] < held.rot
                {
                    set(&mut s.ghost, G_RECEIPT_EARLY);
                }
                s.worker.receipts[id as usize] = None;
                Reply::Done
            }
        }
    }

    /// The daemon clears a row; the receipt it authorizes must be gone.
    fn clear_row(&self, s: &mut State, id: u8, ghost: u32) {
        if s.worker.receipts[id as usize].is_some_and(|receipt| !receipt.foreign) {
            set(&mut s.ghost, ghost);
        }
        s.rows[id as usize] = None;
    }

    /// What the daemon does next in a drain after one receipt is settled.
    fn drain_continue(&self, s: &mut State, more: bool) {
        if more && !s.worker.alive {
            // The next page cannot be read: the drain ends with an error.
            s.drain = IDLE_DRAIN;
        } else if more {
            s.drain.ph = DrainPh::Reading;
            s.flights[Conn::Drain as usize] = Some(Flight {
                kind: Kind::ReadPage,
                reply: self.page(s, s.drain.cursor),
            });
        } else {
            self.drain_finish(s);
        }
    }

    fn drain_finish(&self, s: &mut State) {
        let proves = match self.mutant {
            Mutant::PruneOnDeferredScan => !s.drain.rpc_failed,
            Mutant::PruneAfterRpcFailure => !s.drain.deferred,
            _ => ScanEnd {
                deferred: s.drain.deferred,
                rpc_failed: s.drain.rpc_failed,
            }
            .proves_absence(),
        };
        if proves {
            for op in 0..OPS {
                let id = op as u8;
                if s.rows[op].is_none() || s.drain.seen & (1 << id) != 0 {
                    continue;
                }
                let move_active = id == MOVE_ID && s.mv.is_some_and(|mv| mv.real().is_active());
                if move_active && self.mutant != Mutant::PruneIgnoresMoveActive {
                    continue;
                }
                self.clear_row(s, id, G_PRUNED_LIVE);
                set(&mut s.witness, W_ROW_PRUNED);
            }
        }
        s.drain = IDLE_DRAIN;
    }

    /// A reply that cannot reach the daemon: the caller sees an error.
    fn fail(&self, s: &mut State, conn: Conn) {
        match conn {
            Conn::Drain => match s.drain.ph {
                DrainPh::Reading => s.drain = IDLE_DRAIN,
                DrainPh::Acking { more, .. } => {
                    s.drain.rpc_failed = true;
                    self.drain_continue(s, more);
                }
                DrainPh::Idle | DrainPh::Adopted { .. } => {}
            },
            Conn::Sync => s.sync = SyncPh::Idle,
            Conn::Harvest => {
                if s.stop.ph == StopPh::Reading {
                    // The read failed: the path goes on, and says so.
                    s.excused = true;
                    s.stop.ph = StopPh::Harvested;
                }
            }
            Conn::Move => {}
        }
    }

    fn deliver(&self, s: &mut State, conn: Conn, flight: Flight) {
        match (conn, flight.reply) {
            (
                Conn::Drain,
                Reply::Page {
                    item,
                    more,
                    deferred,
                },
            ) => {
                if self.mutant != Mutant::PruneOnDeferredScan {
                    s.drain.deferred |= deferred;
                }
                let more = more && self.mutant != Mutant::SinglePageScan;
                let last = item.map(|(id, _)| format!("op{id}"));
                let cursor = s.drain.cursor.map(|id| format!("op{id}"));
                if !page_advances(cursor.as_deref(), last.as_deref(), more) {
                    s.drain = IDLE_DRAIN;
                    return;
                }
                let Some((id, receipt)) = item else {
                    self.drain_finish(s);
                    return;
                };
                s.drain.cursor = Some(id);
                s.drain.seen |= 1 << id;
                let authorized = self.mutant == Mutant::AuthorizeByWorkerIdentity
                    || row_authorizes(&s.rows, id, receipt.owner, self.kind);
                let source = if s.exists[receipt.owner as usize] {
                    SourceProfile::Present
                } else {
                    SourceProfile::Missing
                };
                let plan = receipt_plan(authorized, source);
                if plan == ReceiptPlan::Adopt
                    && !row_authorizes(&s.rows, id, receipt.owner, self.kind)
                {
                    set(&mut s.ghost, G_UNAUTHORIZED);
                }
                match plan {
                    ReceiptPlan::Refuse | ReceiptPlan::Retain => {
                        self.drain_continue(s, more);
                    }
                    ReceiptPlan::Adopt | ReceiptPlan::DiscardWithoutAdopting => {
                        if plan == ReceiptPlan::Adopt && adopt_into(s, receipt.owner, receipt.rot) {
                            set(&mut s.witness, W_RECEIPT_ADOPTED);
                        }
                        if self.mutant == Mutant::ClearRowBeforeAck {
                            self.clear_row(s, id, G_ROW_EARLY);
                        }
                        s.drain.ph = DrainPh::Adopted { id, receipt, more };
                    }
                }
            }
            (Conn::Drain, Reply::Done) => {
                let DrainPh::Acking { id, more } = s.drain.ph else {
                    return;
                };
                if s.rows[id as usize].is_some() {
                    set(&mut s.witness, W_ROW_CLEARED);
                    self.clear_row(s, id, G_ROW_EARLY);
                }
                self.drain_continue(s, more);
            }
            (Conn::Drain, Reply::Refused) => {
                let DrainPh::Acking { more, .. } = s.drain.ph else {
                    return;
                };
                s.drain.rpc_failed = true;
                self.drain_continue(s, more);
            }
            (Conn::Drain, Reply::Copy(_)) => {}
            (Conn::Sync, Reply::Copy(copy)) => s.sync = SyncPh::Decide(copy),
            (Conn::Sync, _) => s.sync = SyncPh::Idle,
            (Conn::Harvest, Reply::Copy(copy)) => s.stop.ph = StopPh::Read(copy),
            (Conn::Harvest, _) => self.fail(s, Conn::Harvest),
            (Conn::Move, Reply::Done) => {
                if s.mv == Some(Mv::DestinationStarting) {
                    s.mv = Some(Mv::DestinationOwns);
                }
            }
            (Conn::Move, _) => {
                set(&mut s.witness, W_MOVE_REFUSED);
                s.mv = Some(Mv::Failed);
            }
        }
    }

    /// `harvest_decision` on a copy read from the home.
    fn harvest(&self, s: &State, copy: Option<(u8, u8)>, writer_gone: bool) -> Harvest {
        let Some(home) = s.home else {
            return Harvest::Skip(SkipReason::NoStagedHome);
        };
        let custody = self.custody(s);
        let expected = format!("p{}", s.sess);
        let owner = format!("p{}", home.ownership);
        harvest_decision(&HarvestFacts {
            kind: self.kind,
            custody,
            staged_home_owned: true,
            ownership_profile: (self.mutant != Mutant::HarvestIgnoresOwnership)
                .then_some(owner.as_str()),
            expected_profile: &expected,
            profile: if s.exists[s.sess as usize] {
                ProfileState::Present
            } else {
                ProfileState::Missing
            },
            staged_is_profile_file: false,
            writer_gone,
            reload_commit_pending: self.reads_reload_log && s.worker.wal,
            copy: if copy.is_some() {
                CopyReading::Present { harvestable: true }
            } else {
                CopyReading::Absent
            },
        })
    }

    /// The destructive end of a stop path: the home goes, or is staged again.
    fn finish_stop(&self, s: &mut State) {
        let Some(path) = s.stop.path else { return };
        match path {
            StopPath::Close | StopPath::Suspend | StopPath::Destroy | StopPath::HostDestroy => {
                set(&mut s.witness, W_STOP_REMOVES);
                s.home = None;
                s.worker.alive = false;
                s.worker.writer = false;
            }
            StopPath::Park | StopPath::WorkerReplacement | StopPath::InPlaceMove => {
                set(&mut s.witness, W_RESTAGED);
                let custody = login_custody(
                    self.kind,
                    true,
                    self.target,
                    LoginScheme::NativeFile,
                    &LinkObservation::ToBeStaged,
                    &profile_file(s.sess),
                );
                s.home = Some(Home {
                    login: if custody == Custody::LinkedToProfile {
                        Login::Link { to: s.sess }
                    } else {
                        Login::Copy {
                            owner: s.sess,
                            rot: s.pgen[s.sess as usize],
                        }
                    },
                    ownership: s.sess,
                });
                s.worker.alive = true;
                s.worker.writer = true;
            }
        }
        s.stop.ph = StopPh::Finished;
    }

    /// `capture_retired_login`: the worker reads the source home.
    fn capture(&self, s: &mut State) {
        let Some(home) = s.home else {
            s.worker.receipts[MOVE_ID as usize] = None;
            return;
        };
        if s.worker.writer {
            set(&mut s.ghost, G_LIVE_WRITER);
        }
        let copy = copy_of(home);
        let owner = format!("p{}", home.ownership);
        let decision = harvest_decision(&HarvestFacts {
            kind: self.kind,
            custody: Custody::Copy,
            staged_home_owned: true,
            ownership_profile: Some(&owner),
            expected_profile: &owner,
            profile: ProfileState::Present,
            staged_is_profile_file: false,
            writer_gone: true,
            reload_commit_pending: false,
            copy: if copy.is_some() {
                CopyReading::Present { harvestable: true }
            } else {
                CopyReading::Absent
            },
        });
        let skip_by_mutant =
            self.mutant == Mutant::CaptureOnlyCodex && self.kind != HarnessKind::Codex;
        s.worker.receipts[MOVE_ID as usize] = match (decision, copy) {
            (Harvest::Adopt, Some((copy_owner, rot))) if !skip_by_mutant => {
                if copy_owner != home.ownership {
                    set(&mut s.ghost, G_HARVEST_ACROSS);
                }
                Some(Receipt {
                    owner: home.ownership,
                    rot,
                    foreign: false,
                })
            }
            _ => None,
        };
    }

    /// `reconcile_retired_login`.
    fn restore(&self, s: &mut State) {
        let (Some(candidate), Some(home)) = (s.worker.candidate, s.home) else {
            return;
        };
        let receipt = s.worker.receipts[MOVE_ID as usize];
        let destination_bytes = match home.login {
            Login::Copy { owner, rot } => grant_bytes(owner, rot),
            _ => Vec::new(),
        };
        let destination = match home.login {
            Login::Absent => Destination::Absent,
            Login::Link { .. } => Destination::Link,
            Login::Copy { .. } => Destination::Regular(&destination_bytes),
        };
        let receipt_bytes = receipt.map(|receipt| grant_bytes(receipt.owner, receipt.rot));
        let same = receipt.is_some_and(|receipt| receipt.owner == candidate.dest);
        let mut plan = restore_plan(&RestoreFacts {
            shares_profile_login: candidate.link,
            receipt: receipt_bytes.as_deref(),
            same_profile_and_harness: same,
            destination,
            kind: HarnessKind::Codex,
        });
        if same && plan != Restore::Write {
            if self.mutant == Mutant::RestoreOverNewer
                && matches!(plan, Restore::Keep(KeepReason::DestinationIsNewer))
            {
                plan = Restore::Write;
            }
            if self.mutant == Mutant::RestoreFollowsLink && matches!(home.login, Login::Link { .. })
            {
                plan = Restore::Write;
            }
        }
        if plan != Restore::Write {
            return;
        }
        let Some(receipt) = receipt else { return };
        match home.login {
            Login::Link { to } => {
                set(&mut s.ghost, G_RESTORE_LINK);
                s.pgen[to as usize] = receipt.rot;
            }
            Login::Copy { owner, rot } => {
                if owner == receipt.owner && receipt.rot < rot {
                    set(&mut s.ghost, G_RESTORE_DOWNGRADE);
                }
                set(&mut s.witness, W_RESTORED);
                s.home = Some(Home {
                    login: Login::Copy {
                        owner: receipt.owner,
                        rot: receipt.rot,
                    },
                    ..home
                });
            }
            Login::Absent => {
                set(&mut s.witness, W_RESTORED);
                s.home = Some(Home {
                    login: Login::Copy {
                        owner: receipt.owner,
                        rot: receipt.rot,
                    },
                    ..home
                });
            }
        }
    }

    /// One step of `apply_committed_reload`.
    fn apply(&self, s: &mut State, step: u8) {
        let Some(home) = s.home else { return };
        let candidate = s.worker.candidate;
        match step {
            0 => {
                s.home = Some(Home {
                    login: Login::Absent,
                    ..home
                })
            }
            1 => {
                if let Some(candidate) = candidate {
                    s.home = Some(Home {
                        login: Login::Copy {
                            owner: candidate.dest,
                            rot: candidate.rot,
                        },
                        ..home
                    });
                }
                if self.mutant == Mutant::CaptureAfterOverlay {
                    self.capture(s);
                }
            }
            2 => {
                if let Some(candidate) = candidate
                    && candidate.link
                {
                    s.home = Some(Home {
                        login: Login::Link { to: candidate.dest },
                        ..home
                    });
                }
            }
            3 => self.restore(s),
            4 => {
                if let Some(candidate) = candidate {
                    s.home = s.home.map(|home| Home {
                        ownership: candidate.dest,
                        ..home
                    });
                }
            }
            _ => {
                s.worker.wal = false;
                s.worker.reload = Reload::Idle;
                s.worker.writer = true;
                s.worker.held = false;
                s.worker.candidate = None;
                set(&mut s.witness, W_RELOAD_DONE);
                return;
            }
        }
        s.worker.reload = Reload::Applying(step + 1);
    }
}

// ---- the transition relation ---------------------------------------------

impl Model for Custodian {
    type State = State;
    type Action = Action;

    fn init_states(&self) -> Vec<State> {
        let b = &self.init.budget;
        assert!(
            b.crash > 0 && b.worker_crash > 0 && b.lost > 0,
            "a scenario may not disable a fault: daemon crash, worker crash or lost reply"
        );
        vec![self.init.clone()]
    }

    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        let w = &s.worker;
        let stopping = !matches!(s.stop.ph, StopPh::Idle | StopPh::Finished);
        if s.budget.crash > 0 {
            out.push(Action::DaemonCrash);
        }
        if s.budget.worker_crash > 0 && w.alive && !stopping {
            out.push(Action::WorkerCrash);
        }
        if !w.alive && s.home.is_some() && !stopping {
            out.push(Action::WorkerRecover);
        }
        for conn in CONNS {
            if s.flights[conn as usize].is_some() {
                out.push(Action::Deliver(conn));
                if s.budget.lost > 0 {
                    out.push(Action::Lose(conn));
                }
            }
        }
        if s.budget.refresh > 0
            && w.alive
            && w.writer
            && !w.held
            && s.home.is_some_and(|home| home.login != Login::Absent)
        {
            out.push(Action::Refresh);
        }
        if self.sync {
            if s.sync == SyncPh::Idle
                && s.budget.syncs > 0
                && w.alive
                && s.home.is_some()
                && s.stop.ph == StopPh::Idle
                && (self.mutant == Mutant::SyncIgnoresFence
                    || !self.fenced(s) && self.can_request(s, Conn::Move))
                && self.can_request(s, Conn::Sync)
            {
                out.push(Action::SyncStart);
            }
            if matches!(s.sync, SyncPh::Decide(_)) {
                out.push(Action::SyncDecide);
            }
            if matches!(s.sync, SyncPh::PushSent(_)) && w.alive {
                out.push(Action::PushArrive);
            }
        }
        if s.stop.ph == StopPh::Idle
            && s.budget.stops > 0
            && s.home.is_some()
            && s.sync == SyncPh::Idle
        {
            for path in &self.paths {
                out.push(Action::StopBegin(*path));
            }
        }
        if let Some(path) = s.stop.path {
            match s.stop.ph {
                StopPh::Requested => out.push(Action::StopWorker),
                StopPh::WriterGone => {
                    if self.calls_harvest(path) {
                        if self.can_request(s, Conn::Harvest) {
                            out.push(Action::HarvestSend);
                        }
                    } else {
                        out.push(Action::StopFinish);
                    }
                }
                StopPh::Read(_) => out.push(Action::HarvestApply),
                StopPh::Harvested => out.push(Action::StopFinish),
                StopPh::Idle | StopPh::Reading | StopPh::Finished => {}
            }
        }
        if self.reload || self.drain {
            if s.mv.is_none() && s.budget.moves > 0 && s.stop.ph == StopPh::Idle {
                out.push(Action::MoveBegin);
            }
            if matches!(s.mv, Some(Mv::Capturing | Mv::DestinationStarting))
                && w.alive
                && self.can_request(s, Conn::Move)
                && w.reload == Reload::Idle
                && !w.wal
                && w.candidate.is_some()
                && (self.unserialized_jobs || s.drain.ph == DrainPh::Idle && s.sync == SyncPh::Idle)
            {
                out.push(Action::MoveRestart);
                if s.budget.busy > 0 {
                    out.push(Action::MoveRestartBusy);
                }
            }
            if matches!(s.mv, Some(Mv::DestinationStarting))
                && w.alive
                && self.can_request(s, Conn::Move)
                && (w.wal || matches!(w.reload, Reload::Applying(_)) || w.candidate.is_none())
            {
                // The daemon asks again after a lost reply.
                out.push(Action::MoveRestart);
            }
            if matches!(s.mv, Some(Mv::Capturing | Mv::DestinationStarting))
                && w.reload == Reload::Idle
                && !w.wal
                && w.candidate.is_some()
                && s.flights[Conn::Move as usize].is_none()
            {
                out.push(Action::MoveFail);
            }
            if s.mv == Some(Mv::DestinationOwns)
                && w.reload == Reload::Idle
                && !w.wal
                && s.home.is_some_and(|home| home.ownership == s.dest)
            {
                out.push(Action::MoveFinish);
            }
        }
        if self.reload && w.alive {
            match w.reload {
                Reload::Arrived => out.push(Action::Reap),
                Reload::Reaped => out.push(Action::Capture),
                Reload::Captured => out.push(Action::WriteWal),
                Reload::Applying(_) => out.push(Action::Apply),
                Reload::Idle => {}
            }
            if self.mutant == Mutant::CaptureBeforeReap && w.reload == Reload::Arrived {
                out.push(Action::Capture);
            }
        }
        if self.drain
            && s.drain.ph == DrainPh::Idle
            && s.budget.drains > 0
            && s.rows.iter().any(Option::is_some)
            && w.alive
            && self.can_request(s, Conn::Drain)
            && (self.unserialized_jobs || !self.fenced(s) && self.can_request(s, Conn::Move))
        {
            out.push(Action::DrainStart);
        }
        if matches!(s.drain.ph, DrainPh::Adopted { .. })
            && w.alive
            && self.can_request(s, Conn::Drain)
        {
            out.push(Action::DrainAckSend);
        }
        if self.pick && s.budget.picks > 0 {
            out.push(Action::Pick);
        }
    }

    fn next_state(&self, last: &State, action: Action) -> Option<State> {
        let mut s = last.clone();
        match action {
            Action::DaemonCrash => {
                s.budget.crash -= 1;
                set(&mut s.witness, W_DAEMON_CRASH);
                if s.drain.ph != DrainPh::Idle {
                    set(&mut s.witness, W_CRASH_DRAINING);
                    if s.drain.cursor.is_some() {
                        set(&mut s.witness, W_CRASH_PAGING);
                    }
                }
                // Volatile state goes; the durable intent stays, and its
                // progress starts again.
                s.drain = IDLE_DRAIN;
                s.sync = SyncPh::Idle;
                s.flights = [None; 4];
                s.observed = None;
                if !matches!(s.stop.ph, StopPh::Idle | StopPh::Finished) {
                    s.stop.ph = StopPh::Requested;
                }
            }
            Action::WorkerCrash => {
                s.budget.worker_crash -= 1;
                set(&mut s.witness, W_WORKER_CRASH);
                set(
                    &mut s.witness,
                    match last.worker.reload {
                        Reload::Idle => 0,
                        Reload::Arrived => W_CUT_ARRIVED,
                        Reload::Reaped => W_CUT_REAPED,
                        Reload::Captured => W_CUT_CAPTURED,
                        Reload::Applying(step) => W_CUT_APPLY << step,
                    },
                );
                s.worker.alive = false;
                s.worker.writer = false;
                s.worker.held = false;
                // Replies the worker would send, and requests it would act
                // on, are gone: each caller sees an error.
                for conn in [Conn::Drain, Conn::Sync, Conn::Move] {
                    if s.flights[conn as usize].take().is_some() {
                        self.fail(&mut s, conn);
                    }
                }
                if matches!(s.drain.ph, DrainPh::Reading) {
                    self.fail(&mut s, Conn::Drain);
                }
                if let DrainPh::Adopted { more, .. } = s.drain.ph {
                    s.drain.rpc_failed = true;
                    self.drain_continue(&mut s, more);
                }
                if matches!(s.sync, SyncPh::PushSent(_) | SyncPh::Reading) {
                    s.sync = SyncPh::Idle;
                }
            }
            Action::WorkerRecover => {
                s.worker.alive = true;
                if s.worker.wal {
                    s.worker.reload = Reload::Applying(0);
                    s.worker.held = true;
                    if self.mutant == Mutant::RecaptureOnRollForward {
                        s.worker.writer = false;
                        self.capture(&mut s);
                    }
                } else {
                    // No log: the reload never committed, and the old
                    // harness starts again over the old files.
                    s.worker.reload = Reload::Idle;
                    s.worker.held = false;
                    s.worker.writer = true;
                }
            }
            Action::Deliver(conn) => {
                let flight = s.flights[conn as usize].take()?;
                self.deliver(&mut s, conn, flight);
            }
            Action::Lose(conn) => {
                s.budget.lost -= 1;
                let flight = s.flights[conn as usize].take()?;
                s.lost |= Self::lose_bit(flight.kind, flight.reply);
                self.fail(&mut s, conn);
            }
            Action::Refresh => {
                s.budget.refresh -= 1;
                set(&mut s.witness, W_REFRESHED);
                let home = s.home?;
                match home.login {
                    Login::Copy { owner, .. } => {
                        let rot = s.hw[owner as usize] + 1;
                        s.hw[owner as usize] = rot;
                        s.home = Some(Home {
                            login: Login::Copy { owner, rot },
                            ..home
                        });
                    }
                    Login::Link { to } => {
                        let rot = s.hw[to as usize] + 1;
                        s.hw[to as usize] = rot;
                        match self.write {
                            Write::ResolveThenRename => s.pgen[to as usize] = rot,
                            Write::PlainRename => {
                                set(&mut s.witness, W_LINK_REPLACED);
                                s.home = Some(Home {
                                    login: Login::Copy { owner: to, rot },
                                    ..home
                                });
                            }
                        }
                    }
                    Login::Absent => return None,
                }
            }
            Action::SyncStart => {
                s.budget.syncs -= 1;
                let home = s.home?;
                if s.observed.is_none() {
                    s.observed = Some(home.login);
                }
                let custody = self.custody(&s);
                if custody.skips_login_file_sync() && self.true_custody(&s).holds_pullable_copy() {
                    set(&mut s.ghost, G_SKIPPED_COPY);
                }
                if custody.skips_login_file_sync() {
                    return Some(s);
                }
                let reply = if s.worker.held {
                    Reply::Refused
                } else {
                    Reply::Copy(copy_of(home))
                };
                s.flights[Conn::Sync as usize] = Some(Flight {
                    kind: Kind::ReadCopy,
                    reply,
                });
                s.sync = SyncPh::Reading;
            }
            Action::SyncDecide => {
                let SyncPh::Decide(copy) = s.sync else {
                    return None;
                };
                let canonical =
                    (s.pgen[s.sess as usize] > 0).then_some((s.sess, s.pgen[s.sess as usize]));
                match reconcile(&snapshot(canonical), &snapshot(copy)) {
                    SyncAction::Pull => {
                        if !self.true_custody(&s).holds_pullable_copy() {
                            set(&mut s.ghost, G_NON_LOGIN_PULL);
                        }
                        let (owner, rot) = copy?;
                        if owner != s.sess {
                            set(&mut s.ghost, G_PULL_ACROSS);
                        }
                        set(&mut s.witness, W_PULLED);
                        let sess = s.sess;
                        adopt_into(&mut s, sess, rot);
                        s.sync = SyncPh::Idle;
                    }
                    SyncAction::Push => {
                        s.sync = SyncPh::PushSent(s.pgen[s.sess as usize]);
                    }
                    SyncAction::None => s.sync = SyncPh::Idle,
                }
            }
            Action::PushArrive => {
                let SyncPh::PushSent(rot) = s.sync else {
                    return None;
                };
                let refused = s.worker.held && self.mutant != Mutant::InstallIgnoresHold;
                let mut reply = Reply::Refused;
                if !refused {
                    if s.worker.held {
                        set(&mut s.ghost, G_INSTALL_HELD);
                    }
                    let home = s.home?;
                    reply = Reply::Done;
                    match home.login {
                        Login::Link { to } => {
                            if self.mutant == Mutant::WriteThroughLink {
                                set(&mut s.ghost, G_WRITE_THROUGH);
                                s.pgen[to as usize] = rot;
                            } else {
                                // The write is refused: it would go through
                                // a link.
                                reply = Reply::Refused;
                            }
                        }
                        Login::Copy { owner, rot: held } => {
                            if rot > held || owner != s.sess {
                                set(&mut s.witness, W_PUSHED);
                                s.home = Some(Home {
                                    login: Login::Copy { owner: s.sess, rot },
                                    ..home
                                });
                            }
                        }
                        Login::Absent => {
                            s.home = Some(Home {
                                login: Login::Copy { owner: s.sess, rot },
                                ..home
                            });
                        }
                    }
                }
                s.flights[Conn::Sync as usize] = Some(Flight {
                    kind: Kind::Install,
                    reply,
                });
                s.sync = SyncPh::PushReplying;
            }
            Action::StopBegin(path) => {
                s.budget.stops -= 1;
                s.stop = Stop {
                    path: Some(path),
                    ph: StopPh::Requested,
                };
            }
            Action::StopWorker => {
                s.worker.writer = false;
                s.worker.alive = false;
                s.worker.held = false;
                s.stop.ph = StopPh::WriterGone;
            }
            Action::HarvestSend => {
                let home = s.home?;
                s.flights[Conn::Harvest as usize] = Some(Flight {
                    kind: Kind::HarvestRead,
                    reply: Reply::Copy(copy_of(home)),
                });
                s.stop.ph = StopPh::Reading;
            }
            Action::HarvestApply => {
                let StopPh::Read(copy) = s.stop.ph else {
                    return None;
                };
                let writer_gone = !s.worker.writer;
                if !writer_gone {
                    set(&mut s.ghost, G_LIVE_WRITER);
                }
                if let Harvest::Adopt = self.harvest(&s, copy, writer_gone)
                    && let Some((owner, rot)) = copy
                {
                    if owner != s.sess {
                        set(&mut s.ghost, G_HARVEST_ACROSS);
                    }
                    set(&mut s.witness, W_HARVEST_ADOPTS);
                    let sess = s.sess;
                    adopt_into(&mut s, sess, rot);
                }
                s.stop.ph = StopPh::Harvested;
            }
            Action::StopFinish => self.finish_stop(&mut s),
            Action::MoveBegin => {
                s.budget.moves -= 1;
                s.mv = Some(Mv::Capturing);
                s.dest = self.init.dest;
                let link = login_custody(
                    self.kind,
                    true,
                    self.target,
                    LoginScheme::NativeFile,
                    &LinkObservation::ToBeStaged,
                    &profile_file(s.dest),
                ) == Custody::LinkedToProfile;
                s.worker.candidate = Some(Candidate {
                    dest: s.dest,
                    rot: s.pgen[s.dest as usize],
                    link,
                });
                s.rows[MOVE_ID as usize] = Some(s.sess);
                if self.mutant == Mutant::StageBeforeAdmission
                    && let Some(home) = s.home
                {
                    // The destination's login is written into the live home.
                    s.home = Some(Home {
                        login: Login::Copy {
                            owner: s.dest,
                            rot: s.pgen[s.dest as usize],
                        },
                        ..home
                    });
                }
            }
            Action::MoveRestart => {
                s.mv = Some(Mv::DestinationStarting);
                if s.worker.candidate.is_none()
                    || s.worker.wal
                    || matches!(s.worker.reload, Reload::Applying(_))
                {
                    // A retry after the log: the answer is the same.
                    s.flights[Conn::Move as usize] = Some(Flight {
                        kind: Kind::Restart,
                        reply: Reply::Done,
                    });
                } else if self.reload {
                    s.worker.reload = Reload::Arrived;
                    s.worker.held = true;
                } else {
                    // The worker's whole reload as one step.
                    s.worker.writer = false;
                    self.capture(&mut s);
                    for step in 0..=5 {
                        self.apply(&mut s, step);
                    }
                    s.flights[Conn::Move as usize] = Some(Flight {
                        kind: Kind::Restart,
                        reply: Reply::Done,
                    });
                }
            }
            Action::MoveRestartBusy => {
                s.budget.busy -= 1;
                s.mv = Some(Mv::DestinationStarting);
                s.flights[Conn::Move as usize] = Some(Flight {
                    kind: Kind::Restart,
                    reply: Reply::Refused,
                });
            }
            Action::MoveFail => s.mv = Some(Mv::Failed),
            Action::MoveFinish => {
                s.mv = Some(Mv::Completed);
                s.sess = s.dest;
            }
            Action::Reap => {
                s.worker.writer = false;
                s.worker.reload = Reload::Reaped;
            }
            Action::Capture => {
                self.capture(&mut s);
                if s.worker.reload == Reload::Reaped {
                    s.worker.reload = Reload::Captured;
                }
            }
            Action::WriteWal => {
                s.worker.wal = true;
                s.worker.reload = Reload::Applying(0);
                s.flights[Conn::Move as usize] = Some(Flight {
                    kind: Kind::Restart,
                    reply: Reply::Done,
                });
            }
            Action::Apply => {
                let Reload::Applying(step) = s.worker.reload else {
                    return None;
                };
                self.apply(&mut s, step);
            }
            Action::DrainStart => {
                s.budget.drains -= 1;
                s.drain = Drain {
                    ph: DrainPh::Reading,
                    ..IDLE_DRAIN
                };
                let reply = self.page(&s, None);
                if matches!(reply, Reply::Page { more: true, .. }) {
                    set(&mut s.witness, W_PAGED);
                }
                s.flights[Conn::Drain as usize] = Some(Flight {
                    kind: Kind::ReadPage,
                    reply,
                });
            }
            Action::DrainAckSend => {
                let DrainPh::Adopted { id, receipt, more } = s.drain.ph else {
                    return None;
                };
                let reply = self.ack_effect(&mut s, id, &receipt);
                s.flights[Conn::Drain as usize] = Some(Flight {
                    kind: Kind::Ack,
                    reply,
                });
                s.drain.ph = DrainPh::Acking { id, more };
            }
            Action::Pick => {
                s.budget.picks -= 1;
                set(&mut s.witness, W_PICKED);
                let custody = copied_login_custody(self.kind, LoginScheme::NativeFile);
                let missing = native_login_missing(custody, false, self.supplies_key);
                let eligible = !missing || self.mutant == Mutant::EligibleWithoutFile;
                if eligible && !self.supplies_key {
                    set(&mut s.ghost, G_LOGINLESS_PICK);
                }
                let login = codex_login_from_file(LoginFile::Absent);
                let strips = login.is_some() || self.mutant == Mutant::AbsentLoginIsChatGpt;
                if strips && self.supplies_key {
                    set(&mut s.ghost, G_KEY_STRIPPED);
                }
            }
        }
        Some(s)
    }

    fn properties(&self) -> Vec<Property<Self>> {
        macro_rules! ghost {
            ($name:expr, $bit:expr) => {
                Property::<Self>::always($name, |_, s: &State| s.ghost & $bit == 0)
            };
        }
        macro_rules! witness {
            ($name:expr, $bit:expr) => {
                Property::<Self>::sometimes($name, |_, s: &State| s.witness & $bit != 0)
            };
        }
        vec![
            // The newest grant ever issued is held by the profile, a staged
            // copy, or a receipt a row authorizes; a read that failed on the
            // way out is reported instead.
            Property::always("newest_grant_is_held", |_, s: &State| {
                if s.excused {
                    return true;
                }
                (0..2u8).all(|owner| {
                    let o = owner as usize;
                    if !s.exists[o] || s.hw[o] == 0 {
                        return true;
                    }
                    let mut best = s.pgen[o];
                    if let Some(home) = s.home
                        && let Login::Copy { owner: held, rot } = home.login
                        && held == owner
                    {
                        best = best.max(rot);
                    }
                    for (op, receipt) in s.worker.receipts.iter().enumerate() {
                        if let Some(receipt) = receipt
                            && receipt.owner == owner
                            && !receipt.foreign
                            && s.rows[op] == Some(owner)
                        {
                            best = best.max(receipt.rot);
                        }
                    }
                    best >= s.hw[o]
                })
            }),
            // A receipt a Move made always has the row that authorizes it.
            Property::always("receipts_have_authority", |_, s: &State| {
                s.worker.receipts.iter().enumerate().all(|(op, receipt)| {
                    receipt.is_none_or(|receipt| receipt.foreign || s.rows[op].is_some())
                })
            }),
            // Once the worker is quiet, the login, any link and the
            // ownership record name one profile.
            Property::always("home_belongs_to_one_profile", |_, s: &State| {
                let Some(home) = s.home else { return true };
                if !s.worker.alive
                    || s.worker.reload != Reload::Idle
                    || s.worker.wal
                    || s.stop.ph != StopPh::Idle && s.stop.ph != StopPh::Finished
                {
                    return true;
                }
                match home.login {
                    Login::Absent => true,
                    Login::Copy { owner, .. } => owner == home.ownership,
                    Login::Link { to } => to == home.ownership,
                }
            }),
            ghost!("link_is_never_written_through", G_WRITE_THROUGH),
            ghost!("sync_never_skips_a_copy", G_SKIPPED_COPY),
            ghost!("sync_never_pulls_across_profiles", G_PULL_ACROSS),
            ghost!("harvest_never_adopts_across_profiles", G_HARVEST_ACROSS),
            ghost!("receipt_deleted_only_after_install", G_RECEIPT_EARLY),
            ghost!("row_cleared_only_after_acknowledgement", G_ROW_EARLY),
            ghost!("only_authorized_receipts_are_adopted", G_UNAUTHORIZED),
            ghost!("no_install_during_a_reload_hold", G_INSTALL_HELD),
            ghost!("harvest_only_after_the_writer_is_gone", G_LIVE_WRITER),
            ghost!("sync_never_pulls_a_non_login", G_NON_LOGIN_PULL),
            ghost!("no_launch_with_a_loginless_profile", G_LOGINLESS_PICK),
            ghost!("restore_never_writes_through_a_link", G_RESTORE_LINK),
            ghost!("restore_never_replaces_a_newer_login", G_RESTORE_DOWNGRADE),
            ghost!("prune_only_when_absence_is_proven", G_PRUNED_LIVE),
            ghost!("a_key_the_target_supplies_stays", G_KEY_STRIPPED),
            // Every execution ends with nothing half done.
            Property::always("terminal_states_hold_no_open_work", |model, s: &State| {
                !crate::model_check::is_terminal(model, s)
                    || s.home.is_none()
                    || (s.drain.ph == DrainPh::Idle
                        && s.sync == SyncPh::Idle
                        && s.flights.iter().all(Option::is_none)
                        && matches!(s.stop.ph, StopPh::Idle | StopPh::Finished)
                        && s.worker.alive
                        && s.worker.reload == Reload::Idle
                        && !s.worker.wal
                        && !matches!(
                            s.mv,
                            Some(Mv::Capturing | Mv::DestinationStarting | Mv::DestinationOwns)
                        ))
            }),
            witness!("daemon_crash_fired", W_DAEMON_CRASH),
            witness!("worker_crash_fired", W_WORKER_CRASH),
            witness!("daemon_crash_during_drain", W_CRASH_DRAINING),
            witness!("daemon_crash_during_paging", W_CRASH_PAGING),
            witness!("worker_crash_after_arrival", W_CUT_ARRIVED),
            witness!("worker_crash_after_reap", W_CUT_REAPED),
            witness!("worker_crash_after_capture", W_CUT_CAPTURED),
            witness!("worker_crash_before_apply_clear", W_CUT_APPLY),
            witness!("worker_crash_before_apply_overlay", W_CUT_APPLY << 1),
            witness!("worker_crash_before_apply_relink", W_CUT_APPLY << 2),
            witness!("worker_crash_before_apply_restore", W_CUT_APPLY << 3),
            witness!("worker_crash_before_apply_ownership", W_CUT_APPLY << 4),
            witness!("worker_crash_before_apply_finish", W_CUT_APPLY << 5),
            witness!("harness_refreshes_a_copy", W_REFRESHED),
            witness!("harvest_adopts", W_HARVEST_ADOPTS),
            witness!("stop_removes_the_home", W_STOP_REMOVES),
            witness!("stop_restages_the_home", W_RESTAGED),
            witness!("receipt_is_adopted", W_RECEIPT_ADOPTED),
            witness!("row_is_pruned", W_ROW_PRUNED),
            witness!("row_is_cleared_after_acknowledgement", W_ROW_CLEARED),
            witness!("drain_pages", W_PAGED),
            witness!("reload_completes", W_RELOAD_DONE),
            witness!("sync_pulls", W_PULLED),
            witness!("sync_pushes", W_PUSHED),
            witness!("restore_writes", W_RESTORED),
            witness!("a_link_is_replaced", W_LINK_REPLACED),
            witness!("a_profile_is_picked", W_PICKED),
            Property::sometimes("a_link_points_at_another_profile", |_, s: &State| {
                s.home
                    .is_some_and(|home| matches!(home.login, Login::Link { to } if to != s.sess))
            }),
            witness!("a_restart_is_refused", W_MOVE_REFUSED),
            Property::sometimes("reply_lost_read_page", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::ReadPage, Reply::Done) != 0
            }),
            Property::sometimes("reply_lost_ack", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::Ack, Reply::Done) != 0
            }),
            Property::sometimes("refusal_lost_ack", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::Ack, Reply::Refused) != 0
            }),
            Property::sometimes("reply_lost_read_copy", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::ReadCopy, Reply::Done) != 0
            }),
            Property::sometimes("reply_lost_install", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::Install, Reply::Done) != 0
            }),
            Property::sometimes("reply_lost_harvest_read", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::HarvestRead, Reply::Done) != 0
            }),
            Property::sometimes("reply_lost_restart", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::Restart, Reply::Done) != 0
            }),
            Property::sometimes("refusal_lost_restart", |_, s: &State| {
                s.lost & Custodian::lose_bit(Kind::Restart, Reply::Refused) != 0
            }),
        ]
    }
}

impl Custodian {
    fn can_push(&self) -> bool {
        self.init.home.is_some_and(|home| {
            matches!(home.login, Login::Copy { owner, rot }
                if owner == self.init.sess && rot < self.init.pgen[owner as usize])
        })
    }

    /// The fault witnesses this scenario must reach, derived from what it
    /// can do: both crashes, a lost reply for each kind of request it can
    /// send, a lost refusal for each kind it can be refused, a worker crash
    /// at each cut of the reload, and a daemon crash while it drains and
    /// pages. Adding an action to a scenario adds its witness.
    fn fault_witnesses(&self) -> Vec<&'static str> {
        let mut witnesses = vec!["daemon_crash_fired", "worker_crash_fired"];
        let receipts_at_start = self.init.worker.receipts.iter().flatten().count();
        if self.drain {
            witnesses.extend(["reply_lost_read_page", "daemon_crash_during_drain"]);
            // A receipt exists to acknowledge only when a copy can be captured.
            if receipts_at_start > 0
                || self
                    .init
                    .home
                    .is_some_and(|home| matches!(home.login, Login::Copy { .. }))
            {
                witnesses.push("reply_lost_ack");
            }
            if receipts_at_start >= 2 {
                witnesses.push("daemon_crash_during_paging");
            }
            if self.unserialized_jobs {
                witnesses.push("refusal_lost_ack");
            }
        }
        if self.reload || self.drain && self.init.budget.moves > 0 {
            witnesses.push("reply_lost_restart");
        }
        if self.reload {
            witnesses.extend([
                "worker_crash_after_arrival",
                "worker_crash_after_reap",
                "worker_crash_after_capture",
                "worker_crash_before_apply_clear",
                "worker_crash_before_apply_overlay",
                "worker_crash_before_apply_relink",
                "worker_crash_before_apply_restore",
                "worker_crash_before_apply_ownership",
                "worker_crash_before_apply_finish",
            ]);
        }
        if self.init.budget.busy > 0 {
            witnesses.push("refusal_lost_restart");
        }
        if self.sync && self.init.budget.syncs > 0 {
            // Only a session the sync reads can lose the reply.
            if !self.custody(&self.init).skips_login_file_sync() || self.write == Write::PlainRename
            {
                witnesses.push("reply_lost_read_copy");
            }
            if self.can_push() {
                witnesses.push("reply_lost_install");
            }
        }
        if self.paths.iter().any(|path| self.calls_harvest(*path)) {
            witnesses.push("reply_lost_harvest_read");
        }
        witnesses
    }
}

// ---- the checks ------------------------------------------------------------

fn run(model: Custodian) -> impl Checker<Custodian> {
    model.checker().threads(1).spawn_bfs().join()
}

/// Properties production does not satisfy yet, with the scenarios that show
/// it; each has a known-defect test below.
fn known_defects(name: &str) -> &'static [&'static str] {
    match name {
        // The harvest runs on Park and in-place Move alone.
        "stop" => &["newest_grant_is_held"],
        _ => &[],
    }
}

/// The reachability witnesses a scenario must reach besides its faults.
fn required_witnesses(name: &str) -> &'static [&'static str] {
    match name {
        "stop" => &[
            "harness_refreshes_a_copy",
            "harvest_adopts",
            "stop_removes_the_home",
            "stop_restages_the_home",
            "sync_pulls",
            "sync_pushes",
        ],
        "stop_fixed" => &[
            "harvest_adopts",
            "stop_removes_the_home",
            "stop_restages_the_home",
        ],
        "link" => &[
            "a_link_is_replaced",
            "stop_removes_the_home",
            "harvest_adopts",
        ],
        "link_resolving" => &["harness_refreshes_a_copy", "stop_removes_the_home"],
        "scheme" => &[],
        "reload_switch" | "reload_busy" => &[
            "reload_completes",
            "sync_pulls",
            "receipt_is_adopted",
            "row_is_cleared_after_acknowledgement",
        ],
        "reload_busy_refused" => &["a_restart_is_refused"],
        "reload_link" => &["reload_completes"],
        "reload_same" => &["reload_completes", "restore_writes", "receipt_is_adopted"],
        "stop_during_reload_guarded" => &["stop_removes_the_home"],
        "drain" => &[
            "drain_pages",
            "receipt_is_adopted",
            "row_is_pruned",
            "row_is_cleared_after_acknowledgement",
        ],
        "eligibility" | "eligibility_with_key" => &["a_profile_is_picked"],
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
            && !known_defects(name).contains(&property.name)
        {
            checker.assert_no_discovery(property.name);
        }
    }
    for witness in faults.iter().chain(required_witnesses(name)) {
        assert!(
            checker.discovery(witness).is_some(),
            "scenario {name} never reaches {witness}"
        );
    }
    for known in known_defects(name) {
        assert!(
            checker.discovery(known).is_some(),
            "scenario {name}: known defect {known} no longer reproduces; promote it"
        );
    }
    println!(
        "{name}: {} states, {} unique, {:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
}

/// No scenario or test can turn a fault off: the model refuses to start.
#[test]
#[should_panic(expected = "may not disable a fault")]
fn login_custody_machine_a_model_with_a_fault_off_is_refused() {
    let mut model = Custodian::stop(Mutant::None);
    model.init.budget.lost = 0;
    let _ = model.init_states();
}

#[test]
fn login_custody_machine_stop_scenario() {
    check_scenario("stop", Custodian::stop);
}

#[test]
fn login_custody_machine_stop_fixed_scenario() {
    check_scenario("stop_fixed", Custodian::stop_fixed);
}

#[test]
fn login_custody_machine_link_scenario() {
    check_scenario("link", Custodian::link);
}

#[test]
fn login_custody_machine_link_resolving_scenario() {
    check_scenario("link_resolving", Custodian::link_resolving);
}

#[test]
fn login_custody_machine_scheme_scenario() {
    check_scenario("scheme", Custodian::scheme);
}

#[test]
fn login_custody_machine_reload_switch_scenario() {
    check_scenario("reload_switch", Custodian::reload_switch);
}

#[test]
fn login_custody_machine_reload_busy_scenario() {
    check_scenario("reload_busy", Custodian::reload_busy);
}

#[test]
fn login_custody_machine_reload_link_scenario() {
    check_scenario("reload_link", Custodian::reload_link);
}

#[test]
fn login_custody_machine_reload_same_scenario() {
    check_scenario("reload_same", Custodian::reload_same);
}

#[test]
fn login_custody_machine_stop_during_reload_guarded_scenario() {
    check_scenario(
        "stop_during_reload_guarded",
        Custodian::stop_during_reload_guarded,
    );
}

#[test]
fn login_custody_machine_drain_scenario() {
    check_scenario("drain", Custodian::drain_scenario);
}

#[test]
fn login_custody_machine_eligibility_scenarios() {
    check_scenario("eligibility", Custodian::eligibility);
    check_scenario("eligibility_with_key", Custodian::eligibility_with_key);
}

#[test]
fn login_custody_machine_park_scenario() {
    check_scenario("park", Custodian::park);
}

#[test]
fn login_custody_machine_park_mixed_scenario() {
    check_scenario("park_mixed", Custodian::park_mixed);
}

#[test]
fn login_custody_machine_link_stale_scenario() {
    check_scenario("link_stale", Custodian::link_stale);
}

#[test]
fn login_custody_machine_reload_same_stale_scenario() {
    check_scenario("reload_same_stale", Custodian::reload_same_stale);
}

#[test]
fn login_custody_machine_reload_link_same_scenario() {
    check_scenario("reload_link_same", Custodian::reload_link_same);
}

/// One mutant per catalogued defect that a pure decision can express, with
/// the property it breaks and the smallest scenario that shows it.
fn mutant_rows() -> Vec<(Mutant, Scenario, &'static str)> {
    vec![
        // G7-4 (#1698): capture after the overlay.
        (
            Mutant::CaptureAfterOverlay,
            Custodian::reload_switch,
            "newest_grant_is_held",
        ),
        // G7-4 (#1699): only Codex copies are captured.
        (
            Mutant::CaptureOnlyCodex,
            Custodian::reload_switch,
            "newest_grant_is_held",
        ),
        // G7-4/G7-5: capture before the bridge is reaped.
        (
            Mutant::CaptureBeforeReap,
            Custodian::reload_switch,
            "harvest_only_after_the_writer_is_gone",
        ),
        // G7-5: recovery captures a partly promoted home.
        (
            Mutant::RecaptureOnRollForward,
            Custodian::reload_switch,
            "harvest_never_adopts_across_profiles",
        ),
        (
            Mutant::RecaptureOnRollForward,
            Custodian::reload_switch,
            "newest_grant_is_held",
        ),
        // G7-1 (#1633): the park does not harvest.
        (
            Mutant::ParkSkipsHarvest,
            Custodian::park,
            "newest_grant_is_held",
        ),
        // G7-2 (#1638): the pull ignores the ownership record.
        (
            Mutant::HarvestIgnoresOwnership,
            Custodian::park_mixed,
            "harvest_never_adopts_across_profiles",
        ),
        // G7-2 (#1638): destination files staged into the live home.
        (
            Mutant::StageBeforeAdmission,
            Custodian::reload_busy,
            "home_belongs_to_one_profile",
        ),
        (
            Mutant::StageBeforeAdmission,
            Custodian::reload_busy,
            "sync_never_pulls_across_profiles",
        ),
        // G7-2 (#1638): sync ignores the in-place Move fence. The worker's
        // hold has lifted before the daemon records the Move, so only the
        // fence keeps the pull from taking the destination's login.
        (
            Mutant::SyncIgnoresFence,
            Custodian::reload_switch,
            "sync_never_pulls_across_profiles",
        ),
        // G7-3: a late install lands during the hold.
        (
            Mutant::InstallIgnoresHold,
            Custodian::unserialized_pushing,
            "no_install_during_a_reload_hold",
        ),
        // G7-6: acknowledgement deletes a receipt that changed.
        (
            Mutant::AckUnconditional,
            Custodian::unserialized,
            "receipt_deleted_only_after_install",
        ),
        // G7-6: a backlog read as one page.
        (
            Mutant::SinglePageScan,
            Custodian::drain_scenario,
            "receipts_have_authority",
        ),
        // G7-6: a scan that could not list is read as complete.
        (
            Mutant::PruneOnDeferredScan,
            Custodian::unserialized,
            "prune_only_when_absence_is_proven",
        ),
        // G7-6: restoration through a link, and over a newer destination.
        (
            Mutant::RestoreFollowsLink,
            Custodian::reload_link_same,
            "restore_never_writes_through_a_link",
        ),
        (
            Mutant::RestoreOverNewer,
            Custodian::reload_same_stale,
            "restore_never_replaces_a_newer_login",
        ),
        // G7-7: the receipt's own identity authorizes it.
        (
            Mutant::AuthorizeByWorkerIdentity,
            Custodian::drain_scenario,
            "only_authorized_receipts_are_adopted",
        ),
        // G7-7: the row goes before the acknowledgement.
        (
            Mutant::ClearRowBeforeAck,
            Custodian::drain_scenario,
            "receipts_have_authority",
        ),
        (
            Mutant::ClearRowBeforeAck,
            Custodian::drain_scenario,
            "row_cleared_only_after_acknowledgement",
        ),
        // G7-7: a row is pruned while its Move is active.
        (
            Mutant::PruneIgnoresMoveActive,
            Custodian::drain_scenario,
            "receipts_have_authority",
        ),
        // G6-6 (#1322): the pull's scheme from a second source.
        (
            Mutant::SkipFromSecondSource,
            Custodian::scheme,
            "sync_never_pulls_a_non_login",
        ),
        // G6-7 / G8-2: an inline key read as a native login.
        (
            Mutant::InlineKeyIsNativeLogin,
            Custodian::scheme,
            "sync_never_pulls_a_non_login",
        ),
        // G2-8 / G1-3: custody read from the harness, not the file.
        (
            Mutant::CustodyIgnoresObservation,
            Custodian::link,
            "sync_never_skips_a_copy",
        ),
        (
            Mutant::CustodyIgnoresObservation,
            Custodian::link,
            "newest_grant_is_held",
        ),
        // A link seen once and trusted.
        (
            Mutant::StaleObservationOverrides,
            Custodian::link,
            "sync_never_skips_a_copy",
        ),
        // G1-3: a push written through a link.
        (
            Mutant::WriteThroughLink,
            Custodian::link_stale,
            "link_is_never_written_through",
        ),
        // G8-4 (#1632): a loginless profile is picked.
        (
            Mutant::EligibleWithoutFile,
            Custodian::eligibility,
            "no_launch_with_a_loginless_profile",
        ),
        // G8-3: an absent login file strips the key the target supplies.
        (
            Mutant::AbsentLoginIsChatGpt,
            Custodian::eligibility_with_key,
            "a_key_the_target_supplies_stays",
        ),
    ]
}

fn assert_mutants_caught(group: &str) {
    for (mutant, scenario, property) in mutant_rows() {
        let model = scenario(mutant);
        if mutant_group(&model, mutant) != group {
            continue;
        }
        let checker = run(model);
        println!(
            "{mutant:?} -> {property}: {:?}",
            checker.assert_any_discovery(property).into_actions()
        );
    }
}

/// Which test runs a mutant: the largest scenarios run apart so that each
/// test stays under its time budget.
fn mutant_group(model: &Custodian, mutant: Mutant) -> &'static str {
    if model.unserialized_jobs {
        "unserialized"
    } else if model.reload && model.sync && model.drain {
        "reload"
    } else if model.reload {
        "reload_small"
    } else if model.drain || matches!(mutant, Mutant::ClearRowBeforeAck) {
        "drain"
    } else {
        "custody"
    }
}

#[test]
fn login_custody_machine_mutants_of_custody() {
    assert_mutants_caught("custody");
}

#[test]
fn login_custody_machine_mutants_of_the_drain() {
    assert_mutants_caught("drain");
}

#[test]
fn login_custody_machine_mutants_of_the_reload() {
    assert_mutants_caught("reload");
    assert_mutants_caught("reload_small");
}

#[test]
fn login_custody_machine_mutants_without_job_serialization() {
    assert_mutants_caught("unserialized");
}

/// Every mutant row is run by exactly one of the tests above.
#[test]
fn login_custody_machine_every_mutant_row_has_a_group() {
    for (mutant, scenario, _) in mutant_rows() {
        let group = mutant_group(&scenario(mutant), mutant);
        assert!(["custody", "drain", "reload", "reload_small", "unserialized"].contains(&group));
    }
}

/// Properties no mutant of a production decision breaks, with the reason.
const NO_MUTANT: &[(&str, &str)] = &[(
    "terminal_states_hold_no_open_work",
    "a property of the model's own procedures, kept by `assert_acyclic` and the settled check in \
     every scenario; production has no decision to mutate",
)];

/// Every always-property has a mutant that breaks it, or a stated reason.
#[test]
fn login_custody_machine_every_property_has_a_mutant_or_a_reason() {
    let rows = mutant_rows();
    for property in Custodian::stop(Mutant::None).properties() {
        if !matches!(property.expectation, stateright::Expectation::Always) {
            continue;
        }
        let killed = rows.iter().any(|(_, _, name)| *name == property.name);
        let excused = NO_MUTANT.iter().any(|(name, _)| *name == property.name);
        assert!(
            killed || excused,
            "property {} has no mutant and no reason",
            property.name
        );
        assert!(!(killed && excused), "{} has both", property.name);
    }
}

// ---- known defects -----------------------------------------------------------

/// Close, suspend, destroy, host destroy and worker replacement remove or
/// overwrite a staged home without asking the harvest, so a grant a session
/// refreshed and the sync has not yet pulled is lost. Park, which asks, is
/// the control. The fix asks on every path. Tracked as #1833.
#[test]
fn login_custody_machine_known_defect_harvest_gap() {
    for path in [
        StopPath::Close,
        StopPath::Suspend,
        StopPath::Destroy,
        StopPath::HostDestroy,
        StopPath::WorkerReplacement,
    ] {
        let mut model = Custodian::stop(Mutant::None);
        model.paths = vec![path];
        println!(
            "{path:?}: {:?}",
            run(model.clone())
                .assert_any_discovery("newest_grant_is_held")
                .into_actions()
        );
        model.harvest_everywhere = true;
        run(model).assert_no_discovery("newest_grant_is_held");
    }
    let mut park = Custodian::stop(Mutant::None);
    park.paths = vec![StopPath::Park];
    run(park).assert_no_discovery("newest_grant_is_held");
}

/// The fix reads a stopped home. A worker a crash left half way through a
/// reload has a login of one profile under the ownership record of another,
/// and a harvest that cannot see the log adopts it across profiles.
#[test]
fn login_custody_machine_known_defect_fixed_harvest_reads_a_half_replaced_home() {
    println!(
        "{:?}",
        run(Custodian::stop_during_reload(Mutant::None))
            .assert_any_discovery("harvest_never_adopts_across_profiles")
            .into_actions()
    );
    run(Custodian::stop_during_reload_guarded(Mutant::None))
        .assert_no_discovery("harvest_never_adopts_across_profiles");
}

/// `drain_retired_logins` prunes a row whose receipt it did not list, after
/// asking whether the Move is still active. It asks at the end, after a scan
/// that began earlier, so a drain that overlaps a Move's restart prunes the
/// row of a receipt made after its scan passed. The session actor serializes
/// credential jobs with the Move's restart, which keeps this from happening;
/// the drain does not guard it itself.
#[test]
fn login_custody_machine_known_defect_a_drain_that_overlaps_a_restart_prunes_the_row() {
    let mut model = Custodian::reload_switch(Mutant::None);
    model.unserialized_jobs = true;
    model.init.budget.syncs = 0;
    println!(
        "{:?}",
        run(model.clone())
            .assert_any_discovery("receipts_have_authority")
            .into_actions()
    );
    model.unserialized_jobs = false;
    run(model).assert_no_discovery("receipts_have_authority");
}

/// 1a18fa0c3: a drain that goes on pruning after an acknowledgement failed.
/// With credential jobs serialized against the Move's restart the rest of the
/// scan is as complete as ever, so no property can tell it from production;
/// `ScanEnd::rpc_failed` bites only when nothing serializes the jobs.
#[test]
fn login_custody_machine_a_failed_acknowledgement_does_not_make_a_serialized_scan_unsafe() {
    let model = Custodian::drain_scenario(Mutant::PruneAfterRpcFailure);
    let checker = run(model.clone());
    for property in model.properties() {
        if matches!(property.expectation, stateright::Expectation::Always) {
            checker.assert_no_discovery(property.name);
        }
    }
}
