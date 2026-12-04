# Unify Worker Dispatch Holds and Forbid Un-Useful Overlaps


This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan follows `.agents/PLANS.md` from the repository root and must be maintained in accordance with it. It was spun out of `.agents/plans/1732-relay-simplification.md` (former Milestone S4.3) and must be coordinated with `#1726` (daemon fenced-Move recovery polish, currently in progress).

Revision note (2026-12-04, pass-3): Incorporated MJ Advisor pass-2 items H1–H5 and pass-3 notes: `DispatchGate` stores only ephemeral holds while reading durable holds directly from `RelaySnapshot` (one owner per fact); specified every `WorkspaceLease` follow-up call and the `RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL` capability bump for barrier-free `ReserveIdle` (confirming `WorkspaceLease::acquire` already rejects active turns at `workspace_lease.rs:244-247,283-286` rather than waiting for turn completion, with a dedicated active-turn refusal test); switched transient `Baseline` vs `Upgrade`/`Checkpoint` conflicts to bounded waiter queueing; forbade `InPlaceMove` and `BeginCheckpoint` admission while a `LiveBaselineCut` is pending (keeping only durable-`Move`-then-`Baseline`); and pinned scheduling strictly after `#1732` Stage A and `#1726`.


## Purpose / Big Picture


Inside `mj-worker`, four mechanisms currently pause or gate the promotion of queued session commands: a durable in-place Move hold (`snapshot.in_place_move_hold`, unified on the controller side by `.agents/plans/1722-unify-in-place-move-dispatch-hold-ownership.md`), an idle upgrade/file-write reservation (`ReserveIdle` and `WorkspaceLease::acquire`, currently implemented by submitting `BeginCheckpoint`), a legacy checkpoint barrier (`snapshot.checkpoint_barrier` and `mj-worker/src/relay/checkpoint_hold.rs`), and an orphan-adoption baseline cut (`BeginLiveBaseline`, supporting multiple concurrent adoption waiters). Because these mechanisms grew without one admission predicate, un-useful overlaps are neither cleanly forbidden nor consistently coordinated, and `ReserveIdle` still journals a checkpoint barrier that restart recovery must later interrupt as `OwnerLostOnRestart`.

After this plan lands, one worker-owned `DispatchGate` helper will govern all queue-promotion pauses using **one single source of truth per hold** (reading durable `in_place_move_hold` and `checkpoint_barrier` directly from `RelaySnapshot`, never copying them, while owning only the ephemeral connection-bound holds `UpgradeIdle` and `LiveBaselineCut`). Un-useful overlaps (`Move + Checkpoint`, `Move + Upgrade`, and `Move` arriving while a `Baseline` cut is pending) will be forbidden at admission; transient conflicts where `Baseline` arrives behind a bounded `UpgradeIdle` or `LegacyCheckpointBarrier` will wait inside the existing waiter queue up to its explicit deadline instead of requiring new caller retry loops; the one asymmetric needed overlap (durable `InPlaceMove` already present when `BeginLiveBaseline` adopts an orphan before hold repair) and multi-waiter `Baseline` cuts remain supported; and `ReserveIdle` will stop journaling synthetic checkpoint barriers on protocol-capable workers.


## Progress


- [x] (2026-12-04 02:27Z) Audited all four hold mechanisms across `mj-worker`, `mj-controller`, `mj-session-runtime`, and `mj-daemon`, and confirmed the overlap policy with the user and MJ Advisor.
- [x] (2026-12-04 02:46Z) Authored standalone ExecPlan in `.agents/plans/relay-dispatch-hold-unification.md`.
- [x] (2026-12-04 03:02Z) Incorporated MJ Advisor pass-2 items H1–H5 (single-owner durable reads, `WorkspaceLease` protocol-bump contract, wait-before-refuse for transient conflicts, asymmetric `Move`-after-`Baseline` refusal, and post-`#1732` Stage A / post-`#1726` scheduling).
- [x] (2026-12-04 03:16Z) Completed MJ Advisor pass-3 sign-off and folded pass-3 notes (`WorkspaceLease::acquire` active-turn refusal semantics and `BeginCheckpoint`-behind-`Baseline` cell).
- [ ] Prerequisite audit: verify `mj-controller/src/controller/worker_restart.rs:247-269` never requires an idle reservation for orphan Move-hold repair, and confirm `#1726` and `#1732` Stage A have landed before starting Milestone 1.
- [ ] Milestone 1: Implement single-owner `DispatchGate` (reading durable holds from `RelaySnapshot`, owning ephemeral `UpgradeIdle` and `LiveBaselineCut`), add `RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL`, decouple `ReserveIdle` from `BeginCheckpoint`, and enforce the asymmetric overlap matrix + bounded baseline waiting.
- [ ] Milestone 2: Update `WorkspaceLease` follow-up calls (`verify_reserved_snapshot`, `acquire`, `verify`, `release`, `finish_replacement`) for protocol-capable workers while preserving legacy `BeginCheckpoint`/`ReleaseCheckpoint` compatibility for older workers, and add legacy dual-hold open resolution tests.
- [ ] Milestone 3: Complete overlap-matrix, disconnect-release, bounded-wait timeout, multi-waiter adoption, and `#1722` regression tests.


## Surprises & Discoveries


- Observation: `BeginLiveBaseline` is orphan-adoption quiescence (`mj-controller/src/controller/recovery_scan.rs:403-430`), not live checkpointing, and anticipates competing concurrent adopters (`mj-session-runtime/src/session_manager/standalone.rs:314-325`). Adoption may need a cut before orphan Move-hold repair runs (`mj-controller/src/controller/resume/repair.rs:214-240`), so an already-present durable `InPlaceMove` must allow `BeginLiveBaseline`, whereas a new `InPlaceMove` arriving while a baseline cut is pending is never needed and can be refused cleanly via Move's existing refusal path (`move_session.rs:4410-4436`).
  Evidence: `mj-controller/src/controller/recovery_scan.rs:403-430`; `mj-session-runtime/src/session_manager/standalone.rs:314-325`; `mj-controller/src/controller/resume/repair.rs:214-240`; `mj-controller/src/controller/move_session.rs:4410-4436`.

- Observation: `mj-controller/src/controller/checkpoint/workspace_lease.rs:201-340` depends directly on the checkpoint barrier ID and `ready_cursor` across four follow-up paths: `verify_reserved_snapshot` (201-227) checks `checkpoint_barrier_is_ready(&snapshot, command_id)`, `checkpoint_ready == Some(ready_cursor)`, `validate_checkpoint_barrier_snapshot`, and `safe_to_replace_for`; `acquire` (234-292, used by API workspace file writes) submits `BeginCheckpoint`, polls for ready, and calls `verify`; `verify` (294-306) re-validates `validate_checkpoint_barrier_snapshot` and `safe_to_replace`; and `release` (308-332) submits `ReleaseCheckpoint { barrier_command_id }` and polls until `checkpoint_barrier` clears. Decoupling `ReserveIdle` from `BeginCheckpoint` therefore requires a negotiated protocol capability and explicit wire fields rather than a silent worker-only change.
  Evidence: `mj-controller/src/controller/checkpoint/workspace_lease.rs:201-340`; `mj-worker/src/relay/requests.rs:569-606`.

- Observation: A legacy worker root opened after a crash could theoretically contain both a durable `in_place_move_hold` and a durable `checkpoint_barrier`. Startup recovery (`mj-worker/src/relay/journal.rs:1473-1508`) already interrupts ownerless checkpoint barriers unconditionally on reopen, which naturally restores the exclusive-operation invariant at open without losing the durable Move hold.
  Evidence: `mj-worker/src/relay/journal.rs:1473-1508`.


## Decision Log


- Decision: Keep one owner per hold fact (H1): `DispatchGate` stores ONLY ephemeral connection-owned holds (`UpgradeIdle` and `LiveBaselineCut`) and reads durable holds (`snapshot.in_place_move_hold` and `snapshot.checkpoint_barrier`) directly from `RelaySnapshot` (never duplicating them).
  Rationale: Copying durable holds into a second enum violates the single-owner concurrency rule and creates drift on restart, rollback, or migration.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Add a negotiated protocol capability (`RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL`, advancing `RELAY_PROTOCOL_VERSION` by 1) publishing `active_idle_reservation: Option<ActiveIdleReservation>` on `RelayOperationalState` and adding `RelayRequest::ReleaseIdleReservation { reservation_id }` for barrier-free `ReserveIdle` and `WorkspaceLease` (H2).
  Rationale: `WorkspaceLease` (`workspace_lease.rs:201-340`) validates barrier ID, ready cursor, and explicit release across `verify_reserved_snapshot`, `acquire`, `verify`, and `release`. An explicit protocol capability keeps new daemon <-> old worker compatibility intact while eliminating journaled ownerless checkpoint barriers on new workers.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Use wait-before-refuse for transient connection-owned overlaps (`BeginLiveBaseline` arriving while `UpgradeIdle` or `LegacyCheckpointBarrier` is held waits in the existing baseline waiter queue up to its bounded 30-second deadline rather than failing immediately and requiring caller retry loops), while forbidding `InPlaceMove` admission when a `LiveBaselineCut` is pending (H3, H4).
  Rationale: `UpgradeIdle` and `LegacyCheckpointBarrier` are connection-owned and bounded, so queueing the baseline waiter eliminates speculative caller retry machinery and uses one bounded timeout. Conversely, only "durable Move already present, then Baseline arrives" is needed for orphan adoption; refusing Move while a baseline cut is pending uses Move's existing refusal path (`move_session.rs:4410-4436`).
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Schedule this plan strictly AFTER `#1732` Stage A and `#1726` land on `master`, never concurrently with `#1732` Waves 1–3 (H5).
  Rationale: Both plans touch `mj-worker/src/relay.rs`, `mj-worker/src/relay/commands.rs`, and `mj-worker/src/relay/requests.rs`, and `#1726` modifies Move recovery in `mj-daemon/src/daemon/session_move.rs`. Sequencing eliminates merge conflicts and ensures hold unification is built directly on the simplified SQLite-backed relay.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor


## Outcomes & Retrospective


Not yet implemented (scheduled after `#1732` Stage A and `#1726`).


## Context and Orientation


Inside `mj-worker/src/relay/`, queue promotion (`promote_next_queued_command` and `claim_pending_commands_up_to` in `mj-worker/src/relay/commands.rs`) currently inspects separate fields: `snapshot.in_place_move_hold` (durable across restart), `snapshot.checkpoint_barrier` + `checkpoint_ready_through` (journaled barrier shared today by checkpoints and `ReserveIdle`/`WorkspaceLease`), and process-local `live_baseline_waiters` (`mj-worker/src/relay.rs:594-737`). On the controller side, `mj-controller/src/controller/move_session.rs` owns in-place Moves, `mj-controller/src/controller/checkpoint/workspace_lease.rs` and `worker_restart.rs` own idle worker upgrades and API workspace writes, `mj-controller/src/controller/checkpoint/latched.rs` owns checkpoint barriers, and `mj-controller/src/controller/recovery_scan.rs` + `mj-session-runtime/src/worker_client/relay.rs:1593-1649` own live-baseline orphan adoption.


## Plan of Work


#### Prerequisite Audit (before Milestone 1)


Confirm `#1732` Stage A and `#1726` are merged on `master`. Audit `mj-controller/src/controller/worker_restart.rs:247-269` and `mj-controller/src/controller/resume/repair.rs` to verify that orphan Move-hold repair never requests an `UpgradeIdle` reservation (proving forbidding `Move + Upgrade` cannot deadlock repair). Record verified evidence in `Surprises & Discoveries`.


#### Milestone 1: Single-owner `DispatchGate`, asymmetric overlap matrix, and `RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL`


Create `mj-worker/src/relay/dispatch_hold.rs` holding ONLY ephemeral connection-owned state (`ephemeral_upgrade: Option<EphemeralUpgradeHold>` and `baseline: Option<LiveBaselineCut>`), with methods borrowing `&RelaySnapshot` so durable holds (`snapshot.in_place_move_hold`, `snapshot.checkpoint_barrier`) have exactly one owner:

    pub(crate) struct EphemeralUpgradeHold {
        pub(crate) connection_id: u64,
        pub(crate) reservation_id: String,
        pub(crate) ready_cursor: RelayCursor,
    }

    pub(crate) struct DispatchGate {
        pub(crate) upgrade_idle: Option<EphemeralUpgradeHold>,
        pub(crate) baseline: Option<LiveBaselineCut>,
    }

Enforce the exact overlap matrix inside `DispatchGate` (reading `snapshot.in_place_move_hold` and `snapshot.checkpoint_barrier` directly):
1. `Move + Checkpoint`: **forbid** in both orders. `HoldInPlaceMoveDispatch` refuses when `snapshot.checkpoint_barrier.is_some()` or `upgrade_idle.is_some()` or `baseline.is_some()`; `BeginCheckpoint` refuses when `snapshot.in_place_move_hold.is_some()` or `upgrade_idle.is_some()` or `baseline.is_some()`.
2. `Move + Upgrade`: **forbid** in both orders. `ReserveIdle` returns structured deferral when `snapshot.in_place_move_hold.is_some()`, `snapshot.checkpoint_barrier.is_some()`, `upgrade_idle.is_some()`, or `baseline.is_some()` (as well as when not idle / safe-to-replace / private-reviewer-admitted).
3. `Baseline` arriving while `UpgradeIdle` or `LegacyCheckpointBarrier` is active: **wait, bounded** (H3). Instead of failing immediately with a caller retry loop, enqueue the `BeginLiveBaseline` subscriber into `DispatchGate::baseline`'s waiter list; the cut is held back from firing until the transient `UpgradeIdle` or `LegacyCheckpointBarrier` releases (and the session is quiescent), bounded by the existing 30-second baseline wait deadline (failing cleanly with a typed timeout if the blocking hold does not release in time).
4. `Move` or `BeginCheckpoint` arriving while `Baseline` is pending: **forbid** (H4 / pass-3). `HoldInPlaceMoveDispatch` refuses cleanly when `baseline.is_some()` (handled by Move's existing refusal path at `move_session.rs:4410-4436`), and `BeginCheckpoint` likewise refuses cleanly when `baseline.is_some()` so new barriers never race a pending orphan-adoption cut.
5. Durable `Move` already present when `Baseline` arrives, AND multiple concurrent `Baseline` waiters: **keep**. `BeginLiveBaseline` attaches to `DispatchGate::baseline` (sharing one cut across multiple subscribers, removing only the disconnected subscriber on drop and clearing `baseline` when the last subscriber drops) even when `snapshot.in_place_move_hold.is_some()`.

Add `RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL` in `mj-core/src/relay.rs` (bumping `RELAY_PROTOCOL_VERSION` by 1), add optional `#[serde(default, skip_serializing_if = "Option::is_none")] pub active_idle_reservation: Option<ActiveIdleReservation>` to `RelayOperationalState` (carrying `reservation_id: String` and `ready_cursor: RelayCursor`), and add `RelayRequest::ReleaseIdleReservation { reservation_id: String }` + `RelayResponsePayload::IdleReservationReleased`. On capable workers, `ReserveIdle` installs `DispatchGate::upgrade_idle` directly after atomic idle + safe-to-replace + private-reviewer checks with zero journaled `BeginCheckpoint` command, returning `IdleReservation { reservation_id, ready_cursor, .. }`. Dropping the reserving connection automatically clears `upgrade_idle`, wakes any waiting `baseline` cut, and calls `promote_next_queued_command()`.

Confirm legacy dual-hold open resolution: if a pre-unification root carries both `snapshot.in_place_move_hold` and `snapshot.checkpoint_barrier`, startup recovery (`recover_nonterminal_commands`) interrupts the ownerless `checkpoint_barrier` first, leaving only the durable `in_place_move_hold` active before accepting any requests.


#### Milestone 2: Update `WorkspaceLease` follow-up calls with full old-worker fallback


Update every follow-up path in `mj-controller/src/controller/checkpoint/workspace_lease.rs:71-340` to branch cleanly on `connection.protocol_version() >= RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL`:
1. `reserve_for_replacement` (71-153): on capable workers, `ReserveIdle` returns an ephemeral `reservation_id` and `ready_cursor` (no `BeginCheckpoint` barrier); on older workers, retain existing barrier-based `ReserveIdle` and pre-atomic observed-idle fallback (`88-108`).
2. `verify_reserved_snapshot` (201-227): on capable workers, sync and verify `snapshot.operational.active_idle_reservation` matches `(reservation_id, ready_cursor)` and `snapshot.operational.safe_to_replace_for(harness, replacement)` (no `checkpoint_barrier_is_ready` or `validate_checkpoint_barrier_snapshot` needed); on older workers, keep lines 209-226 unchanged.
3. `acquire` (234-292, API workspace file writes): today `acquire` already requires the session to be idle right now (`ensure!(snapshot.operational.safe_to_replace(harness), ...)` at `workspace_lease.rs:244-247` and `ensure!(!snapshot.operational.has_work_in_flight(), ...)` at `283-286`—it never waits for an active turn to finish). On capable workers, call `ReserveIdle` directly instead of submitting `BeginCheckpoint` + 25 ms polling loop, preserving the exact "refuse immediately during an active turn" contract, then call `verify()`; on older workers, keep the existing `BeginCheckpoint` loop. Add a targeted test verifying an API workspace write arriving during an active turn is refused cleanly on capable workers.
4. `verify` (294-306): on capable workers, sync and verify `active_idle_reservation` still matches `(reservation_id, ready_cursor)` and `safe_to_replace(self.harness)` (ignoring queued prompts waiting behind the reservation); on older workers, keep `validate_checkpoint_barrier_snapshot`.
5. `release` (308-332): on capable workers, send `RelayRequest::ReleaseIdleReservation { reservation_id }` (single synchronous RPC, no 25 ms polling loop!) and release the connection lease; on older workers, keep `ReleaseCheckpoint` + polling.
6. `finish_replacement` (229-232): unchanged (replaces the connection and releases the lease; dropping the old worker connection automatically clears any ephemeral reservation on abort).


#### Milestone 3: Overlap-matrix, waiter-bound, dual-hold open, and `#1722` regression tests


Add targeted tests in `mj-worker/src/relay/` and `mj-controller/src/controller/` covering every overlap cell and lifecycle edge:
`dispatch_gate_forbids_illegal_overlaps_and_allows_durable_move_then_baseline` (verifies Move+Checkpoint forbidden, Move+Upgrade forbidden, Move-after-Baseline forbidden, durable-Move-then-Baseline allowed, and multi-waiter Baseline sharing one cut);
`baseline_waits_for_transient_upgrade_or_checkpoint_and_times_out_cleanly` (verifies wait-before-refuse releases the baseline cut immediately when `UpgradeIdle` or `LegacyCheckpointBarrier` finishes, and returns a clean timeout error if the blocking hold exceeds the bounded deadline);
`reserve_idle_uses_ephemeral_hold_and_releases_on_disconnect_without_checkpoint_barrier` (verifies zero `BeginCheckpoint` commands are journaled, `verify_reserved_snapshot` and `ReleaseIdleReservation` succeed, and disconnect releases queued work);
`legacy_dual_hold_root_interrupts_ownerless_barrier_and_keeps_move_hold_at_open` (verifies a root carrying both durable holds resolves cleanly on reopen);
and full `#1722` (`in_place_move_tests`, `move_session::`, `fenced_recovery_tests`) plus old-worker `WorkspaceLease` fallback regressions.


## Concrete Steps


Run targeted tests via `/home/jonathan/.local/share/mbx/bin/cargo` outside the restricted sandbox:

    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime dispatch_hold
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime in_place_move_tests
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime adoption_cut
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime idle_upgrade_reservation
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller workspace_lease
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller move_session::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller recovery_scan
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller resume::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-daemon fenced_recovery_tests
    /home/jonathan/.local/share/mbx/bin/cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon --all-targets -- -D warnings


## Validation and Acceptance


Acceptance requires five observable proofs: (1) `dispatch_gate_forbids_illegal_overlaps_and_allows_durable_move_then_baseline` passes; (2) `baseline_waits_for_transient_upgrade_or_checkpoint_and_times_out_cleanly` passes; (3) `reserve_idle_uses_ephemeral_hold_and_releases_on_disconnect_without_checkpoint_barrier` proves zero `BeginCheckpoint` writes on new workers while old-worker `WorkspaceLease` fallback still passes; (4) `legacy_dual_hold_root_interrupts_ownerless_barrier_and_keeps_move_hold_at_open` passes; and (5) all `#1722` Move/fenced-recovery tests pass unchanged.


## Idempotence and Recovery


`EphemeralUpgradeHold` and `LiveBaselineCut` live solely in memory and are bound to connection lifecycles, so a crash or disconnect clears them automatically with zero restart cleanup. Durable `in_place_move_hold` retains `#1722`'s exact store-id fence and reconciliation rules. `WorkspaceLease` keeps the legacy `BeginCheckpoint`/`ReleaseCheckpoint` path for all workers below `RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL`.


## Artifacts and Notes


Confirmed asymmetric overlap matrix (2026-12-04):

    Overlap                              Policy        Notes
    Move + Checkpoint (either order)     Forbid        Same-target Move takes no checkpoint (move_session.rs:4250-4254)
    Move + Upgrade (either order)        Forbid        Verify orphan repair needs no idle reservation (worker_restart.rs:247-269)
    Baseline behind Checkpoint/Upgrade   Wait (30 s)   Transient connection-owned hold; queue in baseline waiter
    Move behind pending Baseline         Forbid        Uses Move's existing refusal path (move_session.rs:4410-4436)
    Checkpoint behind pending Baseline   Forbid        Refuses BeginCheckpoint while baseline cut is pending
    Baseline behind durable Move         Keep          Orphan adoption can precede Move-hold repair
    Multiple Baseline waiters            Keep          One cut with multiple subscribers (standalone.rs:314-325)


## Interfaces and Dependencies


Uses existing workspace crates (`mj-core`, `mj-worker`, `mj-session-runtime`, `mj-controller`, `mj-daemon`). No new dependencies or crates.

In `mj-core/src/relay.rs` and `mj-core/src/relay/protocol.rs`:

    pub const RELAY_EPHEMERAL_IDLE_RESERVATION_PROTOCOL: u32 = RELAY_PROTOCOL_VERSION + 1;

    #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
    pub struct ActiveIdleReservation {
        pub reservation_id: String,
        pub ready_cursor: RelayCursor,
    }

    // Added to RelayRequest / RelayResponsePayload:
    // RelayRequest::ReleaseIdleReservation { reservation_id: String }
    // RelayResponsePayload::IdleReservationReleased

In `mj-worker/src/relay/dispatch_hold.rs`:

    pub(crate) struct DispatchGate {
        pub(crate) upgrade_idle: Option<EphemeralUpgradeHold>,
        pub(crate) baseline: Option<LiveBaselineCut>,
    }

    impl DispatchGate {
        pub(crate) fn can_promote_queued_command(&self, snapshot: &RelaySnapshot) -> bool;
        pub(crate) fn check_move_admission(&self, snapshot: &RelaySnapshot, operation_id: &str) -> Result<(), HoldConflict>;
        pub(crate) fn admit_upgrade_idle(&mut self, snapshot: &RelaySnapshot, hold: EphemeralUpgradeHold) -> Result<(), HoldConflict>;
        pub(crate) fn check_checkpoint_admission(&self, snapshot: &RelaySnapshot) -> Result<(), HoldConflict>;
        pub(crate) fn subscribe_baseline(&mut self, waiter: BaselineWaiter) -> Result<(), HoldConflict>;
        pub(crate) fn on_connection_closed(&mut self, connection_id: u64) -> bool;
    }
