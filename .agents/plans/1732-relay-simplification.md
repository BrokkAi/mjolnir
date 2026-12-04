# Simplify the Worker Relay and Migrate Storage to Single-Connection SQLite (#1732)


This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan follows `.agents/PLANS.md` from the repository root and must be maintained in accordance with it.

Revision note (2026-12-04, pass-3 final): Folded in every MJ Advisor pass-2 item (1–12), pass-3 must-fix and small edits (A1-1 through A1-4, B3a, B3b, A0), plus empirical results from the SQLite exclusive-WAL filesystem spike and the S4.2 HOL probe: cut S4.2; simplified `relay.db` to a persistence-image schema (`meta` with `import_source_digest`, `state_parts` including ordered `'mailbox_pending'`, 4 keyed tables, `outbox_events`) diffed generically against one retained `Arc<RelaySnapshot>` (no SQLite savepoints: per-op pre-op clone + single batch diff transaction); replaced presence-based import authority with Option (b) source-digest identity plus corrected `partial/absent` and `absent/stub` rows; added `relay.db-journal` to `RELAY_ROOT_ARTIFACTS` and dropped unused `meta.state_revision`; updated B3a to recompute `DrainGateSnapshot` in `RelayGuard::drop` and use a latch-based stall test; updated B3b to flush ack frontier + chunk buffer on clean shutdown (dropping vague idle cadence, documenting the 50 ms / 16 KiB crash window, naming `unix/dispatch.rs` and `unix.rs` ownership, and freezing shared reader signatures); updated A0 to hold `worker.lock` across the full read, prefer the daemon's own-build worker binary, gate fallback on staged version, and specify `subagent_park.rs` `"unknown"` recovery.


## Purpose / Big Picture


Every active coding session in Mjolnir runs inside a worker process (`mj-worker`) managed by a control-plane daemon (`mj-daemon` over `mj-controller` and `mj-session-runtime`). Inside `mj-worker`, the relay (`DurableRelay`) persists session turn state, queues prompts and peer mailbox messages, and streams ordered observations to the daemon. Today, the relay stores durable state in a hand-rolled event-sourced engine made of a monolithic ~100-field JSON snapshot (`relay-state.json`, up to 405 KB) plus rotating, gzip-compressed JSON-lines journal segments (`relay-journal/`), all guarded by one `std::sync::Mutex` acquired directly on Tokio async worker threads.

This architecture couples mailbox-hook latency to unrelated disk `fsync` calls and makes the relay fragile (~45,000 lines of Rust including tests, 35 breaking state revisions, and 103 protocol versions). Every streamed assistant token (`AgentMessageChunk`) currently clones `RelaySnapshot`, runs the 3,701-line reducer (`apply_relay_event`), serializes `RelayOperationalState`, and calls `file.sync_data()` under the single mutex. Every other state transition additionally rewrites `relay-state.json` via `sync_all` + `rename` + `sync_directory` (three `fsync` calls per transition, six per delivered mailbox hook, and two snapshot syncs plus segment GC on every daemon `Acknowledge`). Because `RelayCell::observe` also takes that same mutex, even an empty Claude or Codex tool-use mailbox hook stalls behind any `fsync` in flight.

After this plan lands, empty Claude (`PostToolBatch`) and Codex (`PostToolUse`) mailbox hooks will answer directly from a lock-free published drain gate without waiting on unrelated disk syncs—proven directly under an injected multi-second sync stall rather than attributing the 38.8-second host-wide stall in `#1732` solely to the relay lock. Claude and Codex `DrainMailbox` will perform zero disk I/O; streaming text chunks will coalesce cleanly inside the serialized relay owner; `Acknowledge` will stop triggering standalone snapshot syncs; the custom JSONL/gzip/snapshot storage engine will be replaced by one exclusive-mode SQLite WAL database (`relay.db`) backed by a generic diff writer against one retained `Arc<RelaySnapshot>`; and `apply_relay_event` will be dissolved incrementally into pure in-memory handler mutations under an identical-event-stream differential oracle plus post-commit SQLite reload equality.

The plan is staged **B -> A** and parallelized across disjoint git worktrees. Worker dispatch-hold unification lives in its own ExecPlan at `.agents/plans/relay-dispatch-hold-unification.md` (scheduled strictly after Stage A and `#1726`). Go port parity is tracked in `#1733` (`go/` is not edited here). Moving UI notification read-state (former S4.1) and actor-level local bulk isolation (former S4.2) are both out of scope for `#1732` for the concrete reasons recorded in `Decision Log`.


## Progress


- [x] (2026-12-04 01:55Z) Completed initial architecture, state/replay, protocol/history, and S4 audits.
- [x] (2026-12-04 02:27Z) Completed MJ Advisor pass-1 review and user confirmation of scope refinements; claimed `#1732` (`agent-in-progress`) and filed Go parity follow-up `#1733`.
- [x] (2026-12-04 02:44Z) Completed follow-up audits (124 candidate `RelayCell` sites and 13 effect families, 23 snapshot-only persistence sites, 319-test bucket triage, `assessment.rs` trimming counterexample, downgrade-fence stub, 5 Python/e2e root readers).
- [x] (2026-12-04 03:01Z) Milestone B1 landed on `origin/master` (`edc7cc5ca`, CI green): monotonic hook timing spans in `<root>/mailbox-hook-timing.jsonl` with per-RPC 5 s `DeadlineStream` budgets and worker persistence-call counters + post-unlock timing logs (`mailbox_hook` 13 passed, `relay_timing_persistence_counters` 1 passed, clippy clean).
- [x] (2026-12-04 03:02Z) Completed Milestone A1 filesystem spike on bundled SQLite 3.54.1 across ext4, ZFS, Podman kernel overlay, and `fuse-overlayfs` (zero `-shm`, `SQLITE_BUSY` exclusion, 100% `SIGKILL` integrity, 0.40 ms p50 on ext4; NFS mounts read-only on this host and untested; unlinked-dir commits return OK without recreating dir).
- [x] (2026-12-04 03:03Z) Completed S4.2 local HOL probe proving `with_bulk` alone cannot fix actor-level inline awaits; cut S4.2 from `#1732`.
- [x] (2026-12-04 03:11Z) Received MJ Advisor pass-3 green light for Wave 2 (and folded A1-1..A1-4, B3a, B3b, A0, and Hold plan notes).
- [x] (2026-12-04 03:14Z) Milestone B3-assess landed on `origin/master` (`acca4198d`, `assessment` 13 passed, clippy clean): zero-wire-change marker-aware `append_trimmed` in `mj-core/src/assessment.rs`.
- [x] (2026-12-04 03:55Z) Milestone B2 landed on `origin/master` (`16980c4a6`..`7170f6816`): process-local `MailboxHookLease` (`RELAY_STATE_VERSION` 35 -> 36), central append-point lease exclusion, `has_live_checkpoint_cut()` guard, atomic lease clearing on commit.
- [x] (2026-12-04 04:45Z) Milestones B3a + B3b landed on `origin/master` (`ba777b4ef`..`a2e6efde2`, merged with upstream live-checkpoint sync `f19dc3947`): lock-free `DrainGateSnapshot` refreshed in-place on `RelayGuard::drop`, non-syncing `Acknowledge` with clean-shutdown receipt flush, and 50 ms / 16 KiB typed `ContentChunk` coalescing.
- [x] (2026-12-04 05:25Z) Milestone A0 landed on `origin/master` (`9aca22d9e`..`02ae6ca42`): shared `RELAY_ROOT_ARTIFACTS` / `RELAY_ROOT_DURABLE_ARTIFACTS` in `mj-core`, pure read-only `mj-worker worker inspect-root`, `inspect_worker_receipts` preferring already-installed current `hel`, `scripts/relay_control.py`, and all 6 Python/e2e external readers converted.
- [x] (2026-12-04 06:49Z) Milestone A1 landed on `origin/master` (`c7a8753f5`..`44a5cfede`, plus macOS `mailbox_hook` `SO_RCVTIMEO` fix `a436e42f3`): additive `mj-worker/src/relay/db/` (`mod`, `schema`, `diff`, `migrate`, `tests`, 31/31 tests), atomic `relay.db.new` staging replacement, `is_corrupt_sqlite` non-corruption open-error protection, unified `ImportSource` (`LegacyState`/`Seed`/`JournalOnly`), shared legacy upgrades and `ensure_store_id`, `retained_through()` outbox cursor validation, plus one-off real-root import probe passing 15/15 stopped local worker roots (`v15`–`v35` + unpersisted crash tail).
- [x] (2026-12-04 08:03Z) Milestone B3c landed on `origin/master` (`1871e6361`..`23d3176bb`, pushed `e1ee11de6`, Linux CI green, Windows `brokk-mj-worker-runtime` clippy clean): dedicated `mj-relay-writer` OS thread (`mj-worker/src/relay/writer.rs`), `RelayCell::lock()`/`observe()`/`RelayGuard` deleted across all callers, cancel-safe Antigravity scan completion and `ReviewerAdmission`/`InPlaceHarnessRestartGuard` writer construction, monotonic `checkpoint_watermark` + `claim_pending_commands_with_checkpoint_limit` + `wake_pending` across `capture_while_open`, subagent reply/peer file reads moved off `RelayWriter`, non-blocking `cancel_prompt_turn` replacing `PauseIf`, and `lock_wait_us` captured at writer closure entry.
- [x] (2026-12-04 10:57Z) Milestone A2a landed on `origin/master` (`b793ffd90`..`7a83fcee3`, plus stand-in relay CI fix `69fd6b342`..`1e6cfd4bf`): `RelayDb` (`relay.db` exclusive WAL) owns live commits, outbox paging, and ACK pruning; `RawRelayAttach` decodes 4 MiB pages and digests off-writer in `spawn_blocking` (preserving `Desynchronized` corrupt-outbox recovery on both sync and async paths); `inspect_read_only` uses `immutable=1` + private `TempDir` WAL copy under shared `worker.lock`; `migrate.rs` skips unreadable pre-snapshot sealed segments while strictly replaying the crash tail; stand-in relay daemon uses per-peer `StandInPeerConfig` handshakes and read-only snapshot checks across cross-crate test fixtures; macOS `wake_tx` `Full(())` flake fixed across 25 test sites.
- [x] (2026-12-04 13:11Z) Milestone A2b landed on `origin/master` (`79a7fd0a7`..`2cf873f85`, pushed `7924ae81b`, Linux CI `47341415261` green): decomposed the 3,698-line `mj-core/src/relay/snapshot/apply.rs` into four cohesive domain modules (`mj-core/src/relay/snapshot/{mailbox,commands,session,assessment}.rs`) plus one unified single-owner classifier/router (`mj-core/src/relay/snapshot/transition.rs`: `RelayObservation::stateful() -> Option<StatefulObservation<'_>>` and `RelaySnapshot::apply_stateful_observation`); removed all live calls and imports of `apply_relay_event` and `observation_changes_state` from `mj-worker/src/relay/journal.rs`; added a zero-clone in-place frontier fast path (`RelayDb::commit_frontier_event` driven by `SnapshotDiff::FrontierOnly` vs `SnapshotDiff::Full` from `diff::persist_snapshot_diff` with `Arc::make_mut` and `debug_assert_eq!(*committed, *working)`); routed `mark_native_session_used` through `commit_snapshot` while spoiling ready checkpoint cuts up front so failed persists cannot leave used native sessions archivable as unused.
- [x] (2026-12-04 13:26Z) Milestone A3 implemented and verified (ready for review): quarantined `apply_relay_event` into `mj-core/src/relay/legacy_apply.rs` (removing `apply` re-exports from `mj-core/src/relay/snapshot.rs`), deleted `observation_changes_state` (`migrate.rs` uses `event.observation.stateful().is_some()`), quarantined the strict read-only legacy JSONL/gzip parser into `mj-worker/src/relay/db/legacy_journal.rs` (retaining `a_read_only_replay_tolerates_a_torn_active_tail_and_serves_the_newest_record`), moved test-only `persist_relay_snapshot` into `relay::test_support`, deleted `mj-worker/src/relay/journal_chaos.rs` plus `JournalReadMode`/`RepairTail`/`Recover`/`seal_active_relay_segment`/`owner_only_create_options`/`stage_snapshot_every_append` and dead `RelayTiming.segment_seals` (18 files, +206 / -1,136 lines, net -930 lines). Verified across `brokk-mj-core relay::` (16/0/0), `brokk-mj-transcript projection` (74/0/0), `brokk-mj-worker-runtime relay::` (496/0/0), `worker_runtime::relay_tests::` (162/0/1), `worker_runtime::unix::` (77/0/0), `brokk-mj-worker --test inspect_root` (2/0/0), `cargo check --workspace --tests`, clippy, and fmt.


## Surprises & Discoveries


- Observation: Bundled SQLite 3.54.1 (`libsqlite3-sys` 0.40.0) opened with `PRAGMA locking_mode = EXCLUSIVE;` first, then `PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;` passed every check on ext4 (`/home/jonathan`, NVMe), ZFS (`/tmp`), Podman kernel overlay, and `fuse-overlayfs`: zero `-shm` file observed, immediate `SQLITE_BUSY` to competing readers and writers, 100% `SIGKILL` row recovery with `PRAGMA integrity_check = ok`, and fastest commit latency of all modes (ext4 NVMe p50 0.40 ms / p99 0.77 ms vs exclusive `DELETE` 0.99 ms / 1.67 ms and `TRUNCATE` 1.41 ms / 3.21 ms; ZFS/overlay/`fuse-overlayfs` p50 0.005–0.041 ms). Both NFS mounts on this host (`/nfs/morannon/{ssd,nvme}`) are mounted read-only, so NFS remains untested. Crucially, after unlinking all DB files and removing the parent directory, all 12 configurations returned `OK` on a subsequent commit into the unlinked open fd (never recreating the directory, but also never surfacing an error).
  Evidence: `.mj/agents/2acc0aa24aaaa0ad5eef4e607ce95281/wal-spike-report.md`; existing error-on-removed-root tests `mj-worker/src/worker_runtime/relay_tests.rs:6256` and `mj-worker/src/relay/journal/tests.rs:2096`.

- Observation: `DurableRelay::operational_state` (`mj-worker/src/relay.rs:1749-1787`) is NOT a pure function of committed `RelaySnapshot`: it overlays ~20 live facts (ACP readiness, last ACP activity, step clock, agent terminals, background commands, activity inference, `ToolsInFlight`, cached login fingerprint, and Jev rate limit), and elicitation reads filter by `operator_away.live_questions()` (`relay.rs:832-851`). Publishing a prebuilt `RelayOperationalState` would therefore serve stale tools and activity between commits.
  Evidence: MJ Advisor pass-2 item 6; `mj-worker/src/relay.rs:832-851,1749-1787`.

- Observation: Flushing a text-coalescing buffer on `Attach` or read-only socket requests creates a pathological feedback loop: each daemon catch-up sends `Attach` + `Acknowledge`, flushing produces a new event, and that event triggers the next catch-up at round-trip rate.
  Evidence: MJ Advisor pass-2 item 7.

- Observation: Local `with_bulk` (`mj-session-runtime/src/worker_client/relay.rs:94-121`) takes `&mut self` and is awaited inline by the session actor (`actor.rs:1372-1385,1642-1662,2467-2470`). `ProjectMemoryTransfer`, `Reviewer`, and `HistoryQuery` already open separate connections/tasks (`standalone.rs:1412-1451`, `actor.rs:6-59,2220-2260`). Opening a second local connection inside `with_bulk` alone would not unblock the actor loop for inline attachment uploads or `InstallSkills`, and refactoring `SessionActor` for out-of-band attachment uploads is outside the worker relay with zero recorded local incidents.
  Evidence: `.mj/agents/8c0fec24179ae69a62cd02e13dddd361/s4-2-hol-probe.md`.

- Observation: `ContextHistory::assistant` trimming (`mj-core/src/assessment.rs:451-476,685-720`) was not chunk-coalescing invariant (`a` × 6,145 + `b` × 10 gave omitted count `69` incrementally vs `11` coalesced), because re-running `trim_middle` counted the previously inserted omission marker. Because `trim_middle` freezes the first `floor_char_boundary(MESSAGE_HEAD_BYTES)` bytes once a message exceeds `MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES`, recognizing an existing marker at `head_end` and updating `(prev_omitted + drop_bytes, new_tail)` makes incremental and coalesced trimming mathematically byte-identical across arbitrary UTF-8 boundaries with ZERO wire or JSON schema change.
  Evidence: `mj-core/src/assessment.rs:451-476,685-720`.

- Observation: Under downgrade-then-upgrade, an older daemon's cleanup removes `relay-state.json` (including a downgrade stub) and `relay-journal/` but does not know about `relay.db`, allowing an older worker to run from a seed or fresh JSON beside the stale `relay.db`. Therefore "`relay.db` complete wins" would resurrect stale state unless `open_or_migrate` enforces an explicit authority table checking `relay-state.json`, `relay-seed.json`, and `relay-journal/` alongside `relay.db`.
  Evidence: MJ Advisor pass-2 item 12; `mj-targets/src/targets/worker_daemon.rs:345-349,451-464`.

- Observation: Every streamed `AgentMessageChunk` currently runs snapshot cloning, `apply_relay_event`, 40-field `operational_state()` JSON serialization, and `file.sync_data()` under the global mutex; every non-chunk transition does three `fsync`s (six per delivered mailbox hook); and every daemon `Acknowledge` (`requests.rs:742-767`, `journal.rs:1232-1293`) triggers two snapshot syncs plus segment GC. Antigravity's hook is `PreInvocation` (not `PostToolBatch`), runs `antigravity_pre_invocation` before the empty check, and may journal `HarnessTurnStarted` or persist the idle clock.
  Evidence: `mj-core/src/relay/snapshot/apply.rs:53-60`; `mj-worker/src/relay/journal.rs:766-782,929-936,1232-1293`; `mj-worker/src/relay/commands.rs:3711-3784`.

- Observation: `apply_relay_event` has zero production callers outside `mj-worker`; `mj-transcript/src/projection/observation.rs:1047-1103` ignores `MailboxHookLeaseCreated`, `MailboxHookLeaseReturned`, and `lease_id` on `MailboxEventsDelivered`; worker restart unconditionally returns persisted leases; and 124 candidate production `RelayCell` sites (`117` `.lock()`, `7` `.observe()` across 87 files at `a3f29414d`) span 13 confirmed in-lock effect families (including `acp/session.rs:2169-2175` synchronous cancel, `worker_runtime/subagents.rs:2305-2447` relay-then-queue persistence, `service_live_baselines`, `TurnContext`, `operator_away`, `verdict.rs`, `accepted_config`, `publish_started`, and `acp/drive.rs:909-934`).
  Evidence: `.mj/agents/d3683eea34ae472e78a2890dd29fddf1/effect-audit.md`; `.mj/agents/82a62eda3e5a9ef8bda038507657b027/stage-a-inventories.md`.

- Observation: Opening an exclusive-mode WAL SQLite database with plain `SQLITE_OPEN_READ_ONLY` creates `-wal`/`-shm` sidecars, and issuing `PRAGMA locking_mode = EXCLUSIVE` on a read-only connection fails with `SQLITE_IOERR_LOCK (3850)`. Holding shared `worker.lock` and opening clean roots (absent or 0-byte `relay.db-wal`) via `file:<url>?immutable=1` (`SQLITE_OPEN_READ_ONLY | SQLITE_OPEN_URI`) performs zero filesystem writes even on `0o500` directories; when `relay.db-wal` is non-empty, copying `relay.db` and `relay.db-wal` into a private `TempDir` lets SQLite execute native WAL recovery on the throwaway copy while keeping the worker root untouched.
  Evidence: `mj-worker/src/relay/db/mod.rs` (`inspect_read_only`), `mj-worker/src/relay/inspect.rs`, and the `0o500` read-only `inspect-root` proof in the A2a upgrade/downgrade test.

- Observation: Deserializing 4 MiB of `RelayEvent` JSON synchronously inside `RelayWriter` during `Attach` took 144 ms in debug builds and failed `a_replaying_controller_does_not_stall_live_event_recording`. Capturing raw `(ordinal, digest, payload)` rows from `outbox_events` on `RelayWriter` (~1–2 ms) and decoding JSON, validating chain links, and computing `relay_state_digest` off-writer in `spawn_blocking` (`RawRelayAttach`) preserves non-blocking live event recording while deleting `DeferredRelayAttach`, `RelayReplayPlan`, `journal_generation`, and `REPLAN_ATTEMPTS`.
  Evidence: `mj-worker/src/relay/replay.rs`, `mj-worker/src/worker_runtime/unix/requests.rs`, and passing `a_replaying_controller_does_not_stall_live_event_recording` in `worker_runtime::relay_tests`.


## Decision Log


- Decision: Cut Milestone S4.2 from `#1732`.
  Rationale: `probe-s4-2-hol` confirmed that `ProjectMemoryTransfer`, `Reviewer`, and `HistoryQuery` already run on separate connections, while remaining inline local bulk stalls (`Submit` attachments, recovery `cache_attachments`, `InstallSkills`) live in `SessionActor` awaiting inline rather than `worker_client`. Changing `with_bulk` alone would not pass the HOL test, and actor-level async upload scheduling is outside `#1732` with no recorded local incident.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Replace the 16-table relational SQLite schema with a minimal persistence-image schema (`meta`, `state_parts` JSON groups including ordered `'mailbox_pending'`, 4 keyed collection tables, and `outbox_events`) written by ONE generic `persist_snapshot_diff(tx, prev: &RelaySnapshot, next: &RelaySnapshot)` function using one retained `Arc<RelaySnapshot>` as diff base, batch rollback base, and read source. Destructure `RelaySnapshot` exhaustively without `..` in both writer and loader (placing visibility helpers / `PartialEq` derives in `mj-core/src/relay/snapshot.rs` where needed), and in `#[cfg(test)]` reload from `relay.db` after every commit and assert full-struct equality with working memory.
  Rationale: With `RelaySnapshot` remaining the in-memory working model, 60 hand-mapped columns only invite silent mapping drift and migrations on every field change. Keeping ordered `pending_mailbox_events` as a JSON part in `state_parts` avoids `AUTOINCREMENT` reordering bugs under generic diff. Generic diff persistence means handlers NEVER write SQL, A2b becomes a pure in-memory refactor, new fields fail to compile until mapped, and `#[cfg(test)]` reload equality catches any persistence omission across the entire test suite.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Promote single-connection exclusive SQLite WAL (`PRAGMA locking_mode = EXCLUSIVE;` first, then `PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;`) for tested local/container filesystems (ext4, ZFS, kernel overlay, `fuse-overlayfs`), with **exclusive `DELETE`** as the single documented fallback candidate if a required target (such as an NFS mount once tested on writable scratch storage) fails exclusive WAL. Keep a 1-line `anyhow::ensure!(self.root.is_dir(), ...)` check before commit.
  Rationale: Our spike proved exclusive WAL creates zero `-shm`, enforces `SQLITE_BUSY` exclusion, recovers 100% across `SIGKILL`, and beats `DELETE`/`TRUNCATE` by 2.5–3.5× on ext4 NVMe. The spike also proved SQLite commits silently to unlinked fds after directory deletion; the 1-line `self.root.is_dir()` check preserves parity with `atomic_write_existing`'s missing-parent error tested by `a_removed_worker_root_reports_a_fatal_failure_to_the_daemon` and `relay_writes_fail_instead_of_recreating_a_deleted_worker_root` without adding replacement-detection machinery.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Fix `mj-core/src/assessment.rs` chunk-coalescing non-invariance via marker-aware `append_trimmed` with ZERO wire or JSON schema changes (keeping compatibility with all existing persisted trimmed messages and avoiding any second format bump).
  Rationale: `trim_middle` freezes the first `floor_char_boundary(MESSAGE_HEAD_BYTES)` bytes once trimmed; updating `(prev_omitted + drop_bytes, new_tail)` at that marker boundary is mathematically byte-identical to single-shot `trim_middle` across all UTF-8 chunking patterns and needs zero protocol/state changes.
  Date/Author: 2026-12-04 / Coordinator

- Decision: Split Milestone B3 into three small sequential commits: B3a (lock-free published `DrainGateSnapshot` for Claude/Codex empty drains under today's mutex), B3b (non-syncing `Acknowledge` + in-relay text coalescing flushed ONLY on non-mergeable record, 50 ms timer, or 16 KiB—never on `Attach`), and B3c (`RelayWriter` thread + typed `RelayOp` + non-blocking effect contract executed in op order before reply and before the next op). Publish only the drain gate in B3a; defer lock-free `Status`/elicitation/queue reads until one shared composition function covers live overlaid facts (`relay.rs:1749-1787`). Keep today's subagent queue order (relay append durable, then queue file write) in B3c rather than inventing a new fence; putting the queue in `relay.db` is the clean future fix.
  Rationale: B3a + B3b deliver 100% of `#1732`'s user-visible latency relief immediately without waiting for the 124-site `RelayWriter` refactor. Running each op's non-blocking effects in the serialized writer before reply and before the next op guarantees no interleaving (solving `acp/session.rs:2169` cancel safety cleanly without fragile per-effect fences).
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Use pre-op working-memory cloning + one batch diff transaction in Stage A (no SQLite `SAVEPOINT`s): for each op in a batch, clone working `RelaySnapshot` before applying in memory and restore that clone on per-op failure; once the batch finishes in memory, execute ONE `BEGIN IMMEDIATE ... COMMIT` transaction writing `persist_snapshot_diff(tx, &self.committed, working)` plus the batch's `outbox_events` rows. On a pre-sync write failure (`ENOSPC` / missing root dir), roll back the transaction and restore working memory from `self.committed: Arc<RelaySnapshot>`. On a failed `fsync` (`SQLITE_IOERR_FSYNC`), fail the batch and stop the worker process so restart recovers from the durable WAL prefix. `Attach` reads run strictly between batches against committed state.
  Rationale: Per-op SQLite savepoints require writing a diff per op against the pre-op snapshot anyway (and writing `diff(committed, working)` per op drops rows inserted by op 1 and deleted by op 2). Pre-op in-memory cloning at ~20 ops/s is negligible, needs zero savepoints, guarantees exact per-op and whole-batch rollback, and ensures `Attach` always observes state and events from the same committed snapshot.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Keep Milestone B1's per-RPC 5-second `DeadlineStream` budgets (separate for Drain, Ack, and Stop) as settled during B1 pre-push review, and keep the existing 2 MiB `RELAY_STATE_BYTE_BUDGET` check (no speculative collection caps).
  Rationale: Sharing one 5 s budget across stdin, drain, and post-delivery ack risks starving ack after stdout flush and causing duplicate delivery; keeping the 2 MiB check prevents un-attachable sessions from unbounded harness-supplied fields (`agent_info`, `available_commands`, `native_agents`) and costs only ~20 checks/s after coalescing.
  Date/Author: 2026-12-04 / User + Coordinator + MJ Advisor

- Decision: Base `open_or_migrate` authority on **source identity digest** (`meta.import_source_digest`, Option (b)) rather than file presence alone: record the SHA-256 identity digest of the exact legacy `relay-state.json` + journal tail or `relay-seed.json` that produced `relay.db`. When `relay.db` is `complete` beside a real `relay-state.json` (`<=36`) or `relay-seed.json`, matching `import_source_digest` means an interrupted cleanup before stub write / seed unlink (keep `relay.db` and finish cleanup!), whereas a differing digest means `relay.db` is stale (post-downgrade or fresh restore -> delete `relay.db*` and re-import!).
  Rationale: Presence-based authority makes cleanup fsync ordering load-bearing—if a worker serves requests before stub replacement or seed unlink reaches disk, power loss would resurrect the old file and cause the next open to discard everything written since. Digest-based identity makes cleanup completely non-load-bearing and cleanly distinguishes interrupted cleanup from post-downgrade activity.
  Date/Author: 2026-12-04 / Coordinator + MJ Advisor

- Decision: Use typed closure dispatch (`RelayCell::write`, `read`, `write_detached`, `write_blocking`) on `mj-relay-writer` rather than a ~150-variant `enum RelayOp`, split `Attach` into on-writer raw SQLite page capture plus off-writer `spawn_blocking` JSON decode/digest (`RawRelayAttach`), and implement zero-write WAL inspection via `file:<url>?immutable=1` for clean roots plus a private `TempDir` copy for non-empty `relay.db-wal`.
  Rationale: Moving all 124 sites onto owned `'static` closures gives the exact same off-Tokio single-owner serialization and non-blocking in-order effect guarantees (including cancel-safe guard construction inside `relay.write(...)` and direct non-blocking `cancel_prompt_turn`) without thousands of boilerplate marshalling lines. `RawRelayAttach` eliminates the 144 ms JSON-decode stall on `RelayWriter` while deleting `DeferredRelayAttach`/`RelayReplayPlan` outright, and `immutable=1` + `TempDir` avoids custom SQLite VFS code while never touching the worker root.
  Date/Author: 2026-12-04 / Coordinator


## Outcomes & Retrospective


All Stage B and Stage A milestones of `#1732` (B1 `edc7cc5ca`, B3-assess `acca4198d`, B2 `16980c4a6`..`7170f6816`, B3a/B3b `ba777b4ef`..`a2e6efde2`, A0 `9aca22d9e`..`02ae6ca42`, A1 `c7a8753f5`..`44a5cfede` + macOS `a436e42f3`, B3c `1871e6361`..`e1ee11de6`, A2a `b793ffd90`..`7a83fcee3` + stand-in CI fix `69fd6b342`..`1e6cfd4bf`, A2b `79a7fd0a7`..`7924ae81b`, and A3) are complete.

Key measurable outcomes:
1. Empty Claude (`PostToolBatch`) and Codex (`PostToolUse`) mailbox hooks now answer lock-free from `Arc<DrainGateSnapshot>` with zero disk I/O and zero waiting on unrelated fsyncs (proven under an injected sync-stall latch), and live mailbox hook leases live process-locally without journal/snapshot writes.
2. All 124 relay access sites run through the dedicated `mj-relay-writer` OS thread (`RelayWriter`) with non-blocking in-order effects, 50 ms / 16 KiB typed `ContentChunk` coalescing backed by marker-invariant `append_trimmed`, and non-syncing `Acknowledge` flushed cleanly on shutdown.
3. Live persistence now runs on single-connection exclusive SQLite WAL (`relay.db`, ext4 NVMe p50 0.40 ms / p99 0.77 ms, zero `-shm`, 100% `SIGKILL` integrity) written through one exhaustive `diff::persist_snapshot_diff` against a retained `Arc<RelaySnapshot>`, with off-writer `RawRelayAttach` page decode/digest, zero-write `inspect-root` (`immutable=1` + private `TempDir` WAL copy under shared `worker.lock`), source-digest-verified idempotent legacy migration (verified 15/15 on real local `v15`–`v35` worker roots plus isolated `v2.81.1` upgrade/downgrade e2e), and full post-commit SQLite reload equality enforced on every commit in tests.
4. The monolithic 3,698-line `apply_relay_event` reducer is dissolved into four domain modules (`mailbox`, `commands`, `session`, `assessment`) plus one single-owner classifier/router (`transition.rs`), with a zero-clone in-place frontier fast path for frontier-only transcript events; legacy replay (`mj-core/src/relay/legacy_apply.rs`) and strict read-only legacy JSONL/gzip parsing (`mj-worker/src/relay/db/legacy_journal.rs`) are quarantined exclusively for migration, legacy stopped-root inspection, and parity tests, removing ~2,400 net lines of custom WAL/segment/chaos/JSONL machinery across A2a and A3.

Deferred follow-ups intentionally outside `#1732`: Go port parity is tracked in `#1733`, and worker dispatch-hold unification is planned separately in `.agents/plans/relay-dispatch-hold-unification.md` (scheduled after `#1726`).


## Context and Orientation


Mjolnir splits control and execution between a control-plane **daemon** (`mj-daemon`, `mj-controller`, `mj-session-runtime`, `mj-store`, `mj-transcript`, `mj-server`) and one data-plane **worker** (`mj-worker`) per live session. Inside `mj-worker`, `DurableRelay` (`mj-worker/src/relay.rs` and submodules `commands.rs`, `journal.rs`, `requests.rs`, `replay.rs`, `checkpoint_hold.rs`, `verdict.rs`, `background.rs`, `reporting.rs`) sits behind `RelayCell` (`std::sync::Mutex<DurableRelay>` plus a `tokio::sync::watch` generation counter at `mj-worker/src/relay.rs:289-358`). Shared contracts live in `mj-core/src/relay.rs`, `mj-core/src/relay/protocol.rs`, `mj-core/src/relay/snapshot.rs`, and `mj-core/src/relay/snapshot/apply.rs`.

Today, each worker root holds `relay-state.json` (`RELAY_STATE_VERSION = 35`, ~100 fields in `RelaySnapshot`) and `relay-journal/` (`active.jsonl` plus 1 MiB gzip segments `segment-<first>-<last>.jsonl.gz`). On `Attach`, the daemon sends `(applied_event_ordinal, applied_event_digest)` and optional `known_state_digest`; the worker replies with the ~40-field `RelayOperationalState` (which overlays ~20 live non-persisted facts at `relay.rs:1749-1787`) or `AttachedWithKnownState`, plus a bounded page of `RelayEvent` records. `mj-session-runtime/src/session_manager/standalone.rs` projects events through `mj-transcript/src/projection/observation.rs` into `mj-store` and calls `Acknowledge(ordinal, digest)` so the worker can garbage-collect acknowledged history.

Terms of art defined in plain language:
A **mailbox hook lease** is the short reservation taken by `mj-worker worker mailbox-hook` (`mj-worker/src/mailbox_hook.rs`) at harness tool boundaries (`PostToolBatch` in Claude, `PostToolUse` in Codex, `PreInvocation` in Antigravity).
A **published drain gate** (`Arc<DrainGateSnapshot>`) is a small immutable snapshot of committed mailbox/steering/harness-mode state published via `tokio::sync::watch` after each commit so empty Claude and Codex `DrainMailbox` calls skip the relay mutex/writer entirely.
**Exclusive-mode SQLite WAL** opens `relay.db` on one writer connection with `PRAGMA locking_mode = EXCLUSIVE;` first, then `PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;`, requiring zero `-shm` mmap file while giving any second process `SQLITE_BUSY`.
A **persistence-image schema** stores `RelaySnapshot` as a few singleton JSON domain rows (`state_parts`) plus keyed rows for large collections (`commands`, `mailbox_pending`, `mailbox_delivered`, `elicitations`, `native_agents`) and `outbox_events`, written by one generic diff function comparing the working `RelaySnapshot` against one retained last-committed `Arc<RelaySnapshot>`.
**Asymmetric protocol compatibility** (`mj-core/src/relay.rs:81-87`, `mj-worker/src/relay/requests.rs:98-124`) means newer daemons always work with older running workers (`1..=RELAY_PROTOCOL_VERSION`), whereas newer workers accept only the current daemon protocol.

All Cargo invocations use `/home/jonathan/.local/share/mbx/bin/cargo` (never plain `cargo` on an `mbx` target directory). Integration tests binding Unix sockets or loopback TCP run outside the restricted terminal sandbox.


## Plan of Work


### Stage B: Immediate #1732 Latency Relief


#### Milestone B1: Monotonic timing instrumentation (Shipped: `edc7cc5ca`)


Implemented monotonic microsecond spans in `mj-worker/src/mailbox_hook.rs` persisted best-effort (no `fsync`, owner-only `0o600`, 1 MiB rotation, zero stdout/stderr leakage, never creating directories) to `<root>/mailbox-hook-timing.jsonl`, with separate per-RPC 5 s deadlines enforced across fragmented reads/writes via `DeadlineStream` so stdin/drain never starve post-delivery ack. Implemented worker-side lock-wait, stage-clone, budget-serialize, journal-sync, snapshot-persist, deferred-`Attach` replan timings, and honest persistence-call counters (`journal_appends`, `snapshot_persists`, `segment_seals`, `acknowledge_snapshot_persists`, `drain_mailbox_persists`, `ack_mailbox_persists`, `agent_message_chunk_appends`) logged strictly *after* dropping `RelayGuard`.


#### Milestone B2: Process-local `MailboxHookLease` (Wave 1, Worktree `w1-b2` — in flight)


Move live hook leases into a process-local field `active_hook_lease: Option<MailboxHookLease>` on `DurableRelay` (`mj-worker/src/relay.rs`), leaving leased events in `self.snapshot.pending_mailbox_events` in original FIFO order until `AckMailbox` commits delivery. Owned files: `mj-core/src/relay.rs`, `mj-core/src/relay/snapshot/apply.rs`, `mj-worker/src/relay.rs` (sole owner of `relay.rs` in Wave 1), `mj-worker/src/relay/commands.rs`, `mj-worker/src/relay/journal.rs`, `mj-worker/src/relay/reporting.rs`, `mj-worker/src/relay/checkpoint_hold.rs`, `mj-worker/src/relay/tests.rs`, `mj-worker/src/worker_runtime/unix/dispatch.rs`.

Enforce active-lease exclusion via one `unleased_pending_mailbox_events()` helper across claim/drain/wake sites AND centrally in `mj-worker/src/relay/journal.rs` before `commit_journal_append` (rejecting any mailbox-consuming record whose keys intersect `active_hook_lease` unless explicitly authorized by that lease's `ack_mailbox`). Claude (`PostToolBatch`) and Codex (`PostToolUse`) drains perform zero journal writes and zero snapshot persists; Antigravity's `PreInvocation` hook path stays intact (`antigravity_pre_invocation` runs before the empty check and may journal `HarnessTurnStarted` or persist idle clock). Cover all four review-identified sites: `ClearContext` clears `active_hook_lease`, `relay/reporting.rs:329-335` checks `active_hook_lease.is_some()` for steering-only leases, `unix/dispatch.rs:399,564` uses the live lease deadline and clears expired leases in memory while promoting idle work, and `commands.rs:1530-1538` counts pending events once without double-counting leased keys. Update `ReadCheckpointMailbox` (`checkpoint_hold.rs:190-205`) to read `pending_mailbox_events` directly (prepending legacy `snapshot.mailbox_hook_lease` only if present). Emit `MailboxEventsDelivered { lease_id: None, .. }` on `ack_mailbox`, extend `apply.rs:2373-2398` to allow `steering: Some(..)` with `lease_id: None`, preserve legacy `MailboxHookLeaseCreated`/`Returned`/`lease_id: Some(..)` replay arms, and advance `RELAY_STATE_VERSION` from `35` to `36` (one-way upgrade; see `Idempotence and Recovery`).


#### Milestone B3-assess: Zero-wire-change chunk-invariant assessment trimming (Wave 1, Worktree `w1-b3-assess` — in flight)


In `mj-core/src/assessment.rs` ONLY, add `append_trimmed(existing: &mut String, delta: &str)` for `ContextHistory::assistant` (`lines 702-706`). When `existing` already carries a `trim_middle` marker starting at `head_end = existing.floor_char_boundary(MESSAGE_HEAD_BYTES)` matching `"\n[... <digits>" + TRIM_MIDDLE_MARKER_SUFFIX`, freeze `&existing[..head_end]`, concatenate `prev_tail + delta`, compute `drop_bytes = tail_buf.ceil_char_boundary(tail_buf.len().saturating_sub(MESSAGE_TAIL_BYTES))`, and emit `prev_omitted + drop_bytes` with `&tail_buf[drop_bytes..]`. Zero wire/JSON schema changes; existing persisted trimmed messages continue seamlessly; unit tests verify `a` × 6,145 + `b` × 10 (omitted count `11`) and multi-byte UTF-8 boundary invariance across arbitrary chunk splits.


#### Milestone B3a: Lock-free published drain gate (Wave 2 — first commit after B2 lands)


Deliver `#1732`'s headline stall fix immediately under today's `RelayCell` mutex without risking stale `operational_state()` live overlays:

Add `DrainGateSnapshot` (`mj-worker/src/relay/view.rs`), a tiny immutable struct containing ONLY the committed inputs required to decide whether a Claude (`PostToolBatch`) or Codex (`PostToolUse`) `DrainMailbox` has nothing to do: harness kind, conversation/native session ID, mailbox delivery mode (tool-boundary vs ACP steering), whether `pending_mailbox_events` has any eligible event for the hook's partition (for Codex `PostToolUse`, any `!is_parent_message()`), and whether a hook-eligible boundary steer is currently pending in `steering`. Note that under B2, leased events remain in `pending_mailbox_events` and active steers remain in `steering` until ack, so "no eligible pending event and no eligible steer" already implies no active lease!

Publish `Arc<DrainGateSnapshot>` via a `tokio::sync::watch::Sender` on `RelayCell` from **one single place**: recompute `DrainGateSnapshot` inside `RelayGuard::drop` and send through `watch` ONLY when the new value differs from the previously published value (`PartialEq`). Because `RelayGuard` holds the mutex, nothing uncommitted exists at guard drop, process-local updates (delivery mode, harness kind) that happen without a journal commit are automatically captured, and no call site can forget to publish! Define **one pure function** `drain_needs_lock(gate: &DrainGateSnapshot, hook_event: &str, conversation_id: Option<&str>) -> bool` called by BOTH the lock-free fast path in `mj-worker/src/worker_runtime/unix/requests.rs` (before calling `relay.lock()`!) AND `drain_mailbox_with_initial_steps` inside `commands.rs` (asserting agreement!). Antigravity `PreInvocation` always enters the lock because `antigravity_pre_invocation` runs before the empty check. Keep `Status`, `ReadPendingElicitation`, and `ReadQueuedCommand` on the lock until a single shared composition function over `(committed Arc<RelaySnapshot>, live relay-owned facts published on change, external sources read at call time)` exists (avoiding stale tools/activity/readiness overlays noted in `Surprises & Discoveries`).

Prove B3a deterministically with a **latch** (not a wall-clock time threshold that can flake on a loaded host): hold an injected sync stall on a latch/barrier while another task invokes empty Claude and Codex `DrainMailbox`, and assert both drains return cleanly while the latch is still held!


#### Milestone B3b: Non-syncing `Acknowledge` and in-relay adjacent text-chunk coalescing (Wave 2 — second commit after B3a)


Land the remaining two user-visible sync reductions inside `DurableRelay` under today's mutex (completing 100% of `#1732`'s user-visible latency relief before the `RelayWriter` refactor!). Do **NOT** change the existing read-only snapshot loader or journal tail reader signatures in `mj-worker/src/relay.rs` and `mj-worker/src/relay/journal.rs` that `W2-A0` and `W2-A1` both call.

First, make `Acknowledge` (`mj-worker/src/relay/requests.rs:742-767`, `journal.rs:1232-1293`) non-syncing: validate `(through_ordinal, through_digest)` against the current frontier, record `pending_acknowledged_through` / `pending_acknowledged_digest` in memory, and return `Acknowledged` with zero snapshot sync. Piggyback persisting the advanced acknowledged frontier onto the next ordinary snapshot persist AND flush it on clean worker shutdown (`mj-worker/src/worker_runtime/unix.rs` — no vague idle timer needed because an unpersisted ack with no later persist only costs retention), and keep segment/receipt GC strictly bounded by `durable_acknowledged_through` (the last durably persisted frontier). A crash before persistence merely retains already-applied events until the daemon's next `Attach` re-ACKs.

Second, add an in-relay adjacent text-chunk coalescing buffer inside `DurableRelay` (`pending_text_chunk: Option<BufferedSessionChunk>`). When `record_session_update` receives a `SessionUpdate::AgentMessageChunk` or `AgentThoughtChunk` text delta, merge it into `pending_text_chunk` using the exact merge predicate in `mj-core/src/transcript.rs:530-566` (text blocks only; matching `message_id`, `_meta`, and `annotations`). Flush `pending_text_chunk` to the journal **ONLY** on four triggers:
1. A non-mergeable record or state-changing command is about to be appended (immediately before it, preserving exact event order and reply attribution across tool calls, completions, cancellations, config updates, and barriers).
2. A lightweight 50 ms timer arm inside `run_relay_coordinator_with_shells` (`mj-worker/src/worker_runtime/unix/dispatch.rs`, alongside `capacity_timer`/`mailbox_lease_timer`/`stop_timer`, armed ONLY when `pending_text_chunk_deadline()` is `Some(...)`).
3. The buffered text reaches 16 KiB.
4. Clean worker shutdown (`mj-worker/src/worker_runtime/unix.rs`, flushing both `pending_text_chunk` and any unpersisted `pending_acknowledged_through` before exit).
**NEVER** flush on `Attach`, `Status`, or read-only socket requests—buffered text is invisible until flushed, preventing the `Attach` -> flush -> event -> next catch-up `Attach` round-trip sync loop! Accepted durability limit: an abrupt worker crash (`SIGKILL` or power loss) can lose up to **50 ms or 16 KiB** of streamed assistant/thought text from the journal. Keep the existing 2 MiB `RELAY_STATE_BYTE_BUDGET` check and standard staging (at ~20 coalesced appends/second, clone + serialize cost is negligible).


#### Milestone B3c: Off-Tokio `RelayWriter` thread, typed `RelayOp`, and non-blocking effect contract (Wave 3 prep — before A2a)


Move `DurableRelay` off Tokio async worker threads onto a dedicated `RelayWriter` OS thread (`mj-worker/src/relay/writer.rs`) to prepare cleanly for single-connection SQLite in Stage A.

Complete type-resolved verification of all 124 candidate `RelayCell` call sites (`acp/drive.rs` [2], `acp/session.rs` [1], `relay/reporting.rs` [3], `relay/reviewer_admission.rs` [2], `work_facts.rs` [2], `worker_runtime/project_tools.rs` [2], `worker_runtime/subagents.rs` [3], `worker_runtime/util_mcp/mod.rs` [1], `unix/antigravity.rs` [9], `unix/kimi.rs` [5], `unix/requests.rs` [5], `unix/dispatch.rs` [53], `unix.rs` [36]) and convert callers to an owned `RelayOp` enum returning `(RelayOutcome, Vec<RelayEffect>)` (no `FnOnce + 'static` closures borrowing `&mut in_flight` or `work_facts`!).

Enforce one crystal-clear **effect contract**:
1. The serialized `RelayWriter` thread executes each op's `Vec<RelayEffect>` in op order **BEFORE sending that op's `oneshot` reply and BEFORE dequeuing the next op or batch**.
2. Every `RelayEffect` MUST be non-blocking (oneshot sends, atomic stores, short watch updates, synchronous non-blocking channel sends like Jev diagnostics, spawning a task handle); anything that must `.await` spawns and re-enters `RelayWriter` as a new `RelayOp`.
3. Because no subsequent `RelayOp` (such as `ClaimPending` starting a new turn) can interleave between a decision and its effect, `acp/session.rs:2169-2175` synchronous ACP cancellation (`drive.rs:1423-1435`: terminal kill, elicitation withdrawal, session-scoped `session/cancel`) preserves turn-identity pinning automatically without fragile per-effect fences!
4. Publish `Arc<DrainGateSnapshot>` (and later `Arc<RelaySnapshot>`) **once per op** (never per intermediate append inside a multi-write handler).
5. **Atomicity note on JSONL during B3c:** Keep today's per-append JSONL durability during B3c (zero throwaway JSONL batch-truncation code!). Ops with multiple appends remain per-append durable in B3c (effects tied to an already-durable append still run even if a later append in the same op fails); full op-atomic rollback ("rolled-back ops emit zero effects") takes effect in Milestone A2a when SQLite transactions replace JSONL!
6. **Subagent queue (`worker_runtime/subagents.rs:2305-2447`):** Do NOT invent a new `(origin_ordinal, request_id)` fence in B3c. Move read-only reply/peer JSON file reads before the `RelayOp`, keep today's exact durability order (relay append durable, then queue file write), document the existing crash gap (if the worker dies between relay commit and queue file write, restart sees no queued entry and caller/parent retries), and leave moving the subagent queue into `relay.db` as a clean post-Stage-A follow-up. For `reporting.rs:449-452`, pass an already-sampled `has_pending_review: bool` into the op instead of calling a queue-locking closure under the writer.
7. Handle all other confirmed effect families via `Vec<RelayEffect>`: `service_live_baselines` oneshot cuts (`journal.rs:935-939`), ACP readiness atomic (`relay.rs:1776-1784,2310-2313`), `TurnContext` updates and Jev diagnostic sends (`journal.rs:836-915`), question-locator task spawns + startup breadcrumbs + goal-resume acks (`dispatch.rs:666-701,1588,1639,1667`), `publish_started` + preparation cancel + `operator_away.set` + `accepted_config` (`unix.rs:474-489,619-637,4560-4562,5202-5212`, `commands.rs:179-190`), `acp/drive.rs:909-934` (`RelayOp::RegisterTerminal` awaits commit before spawning process), and splitting `verdict.rs:54-60` stale-inference cleanup out of nominal reads. Keep `requests.rs:43-62`'s post-response `settle_held_writes` as a separate follow-up step so a held-write replay failure never reverts an already-succeeded request reply.


### Stage A: Single-Connection Exclusive SQLite WAL (`relay.db`)


#### Milestone A0: Shared root-artifact list + `mj-worker worker inspect-root` + convert external readers (Wave 2, parallel with B3a/B3b)


Separate simple **presence/cleanup** from **content inspection** while the format is still JSON:

First, define ONE shared constant list of worker-root storage artifacts in `mj-core/src/relay.rs` (`RELAY_ROOT_ARTIFACTS`: `relay-state.json`, `relay-journal`, `relay-seed.json`, `relay.db`, `relay.db-wal`, `relay.db-shm`, `relay.db-journal` for the `DELETE` fallback). Update `mj-checkpoint/src/checkpoint/restore.rs:234,450-453`, `mj-targets/src/targets/worker_daemon.rs:345-349,451-464`, and `mj-worker-staging/src/worker_binary/process.rs:250-264` to use that single shared list for root presence checks and post-stop cleanup—no spawning a worker binary just to check presence!

Second, add a pure read-only offline subcommand `mj-worker worker inspect-root --root <dir> --mode <receipt-check|summary|export-events> [--command-id <id>...]` (implemented in its own new module `mj-worker/src/relay/inspect.rs` so it never conflicts with `mj-worker/src/relay.rs`!). Specify all four operational invariants explicitly:
1. **Pure read-only loader:** MUST NOT call `DurableRelay::open` (which upgrades v35 -> v36 and runs startup repairs/lease returns at `relay.rs:963-975,1515-1559`); use a pure read-only loader calling the existing read-only snapshot/journal-tail readers without creating, modifying, or repairing any file.
2. **Full-read lock holding & exclusion ownership:** `root_owner.rs` (`mj-worker/src/worker_runtime/root_owner.rs:32,62,124`) uses non-blocking `flock`. The inspector acquires and **holds `worker.lock` for its ENTIRE read** (not just an initial probe) so a worker cannot start mid-read and an active worker is immediately detected with `{"error": "root_in_use_by_live_worker"}` (identical before and after A2a when exclusive SQLite returns `SQLITE_BUSY`). Exclusion owner: daemon lifecycle ownership (`WorkerPermit` / lifecycle serialization) guarantees controller callers never race worker start on the same session; ad-hoc offline scripts (`attention-live-corpus.py`) scanning a live host are the exposed case and fail cleanly if they collide with a starting worker.
3. **Own-build binary preference, version-gated fallback, and `subagent_park` `"unknown"` behavior:** Prefer running the **daemon's own-build worker binary** for inspection whenever available (on localhost directly; on remote/container targets in `subagent_park.rs`, `staging` ALREADY staged the daemon's own-build `mj-worker` binary before launch!), because it is the newest reader and understands every format. Where a remote target has an older staged binary without `inspect-root`, decide fallback from the **known staged worker version / build capability** (not by parsing stderr for `"unrecognized subcommand"`), falling back to fence-aware legacy `relay-state.json` reading: if `format_version > RELAY_STATE_VERSION` (including the `1036` downgrade-fence stub!), return `"unknown"` / error—NEVER `"handled_commands": {}`. In `subagent_park.rs:708-764`, when the answer is `"unknown"` (or either `parked-move:<op>` / `parked-move-started:<op>` is present), preserve the existing non-dead-end behavior at `717-721`: refuse rollback to `previous_session` (preventing split history across targets), leave the session on its destination record, and return `Err(error)` so the next reconnect/recovery restarts or re-attaches cleanly on the destination.
4. **Content modes:** `receipt-check` answers membership in `handled_commands` for `subagent_park.rs` (`parked-move:<op>` and `parked-move-started:<op>` after worker death); `summary` returns `execution`, `latest_ordinal`, `locally_reported_finishes`, and `handled_commands` summary for `origin_delta_suspend.py` and `colocated_p2p.py`; `export-events` streams retained events as JSONL plus `handled_commands` receipts for `attention-live-corpus.py`, `mise_project_tools.py`, `colocated_p2p.py`, and `delegation.py`.


#### Milestone A1: Additive persistence-image `relay.db`, generic `Arc<RelaySnapshot>` diff writer, digest-based authority table, and legacy importer (Wave 2, parallel with B3a/B3b/A0)


Build `mj-worker/src/relay/db/` (`mod.rs`, `schema.rs`, `diff.rs`, `migrate.rs`, `tests.rs`) additively using bundled `rusqlite` (`mj-worker/Cargo.toml:26`), gated cleanly with `#[cfg_attr(not(test), allow(dead_code))]` on `mod db;` until Milestone A2a removes the attribute (so production `clippy --all-targets -- -D warnings` compiles the code with zero warnings!). Also owns any `PartialEq` derives or exhaustive-destructure visibility helper needed in `mj-core/src/relay/snapshot.rs` (disjoint from B3ab and A0).

Configure the single writer connection with `PRAGMA locking_mode = EXCLUSIVE;` as the **very first statement**, followed by `PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL; PRAGMA wal_autocheckpoint = 1000; PRAGMA busy_timeout = 0;` (verified by our spike: zero `-shm`, `SQLITE_BUSY` exclusion, 0.40 ms p50 on ext4 NVMe; promote/discard criteria: if any future required target filesystem such as a writable NFS mount fails exclusive WAL on this same spike harness, switch globally on that target class only after validating **exclusive `DELETE`**—never silently degrade on an arbitrary runtime error). Before every commit, check `anyhow::ensure!(self.root.is_dir(), "worker root {} is missing", self.root.display())` to preserve exact missing-root error parity with `atomic_write_existing`.

Use a clean **persistence-image schema** (7 tables total, no 60-column hand-mapping drift, and ordered `pending_mailbox_events` kept as a JSON part in `state_parts` so front-inserts/reorders never drift under generic diff!):

    CREATE TABLE meta (
        id INTEGER PRIMARY KEY CHECK (id = 1),
        schema_version INTEGER NOT NULL,
        migration_state TEXT NOT NULL, -- 'in_progress' | 'complete'
        import_source_digest TEXT,     -- SHA-256 hex of imported legacy state+journal or seed (Option b)
        store_id TEXT NOT NULL,
        session_id TEXT NOT NULL,
        latest_ordinal INTEGER NOT NULL,
        latest_digest TEXT NOT NULL,
        acknowledged_through INTEGER NOT NULL,
        acknowledged_digest TEXT NOT NULL,
        recovery_floor_ordinal INTEGER NOT NULL,
        recovery_floor_digest TEXT NOT NULL
    );

    -- Small singleton domain groups + small ordered collections stored as compact JSON blobs (~9 rows):
    -- 'execution_activity', 'native_session', 'turn_controls', 'prompt_contexts',
    -- 'assessment_attention', 'delegation_guardian', 'holds', 'command_meta',
    -- 'mailbox_pending' (ordered Vec<MailboxEvent> — small, preserves exact FIFO order under generic diff!)
    CREATE TABLE state_parts (
        part TEXT PRIMARY KEY,
        payload_json TEXT NOT NULL
    );

    -- Keyed rows ONLY for the large/growing unordered map collections:
    CREATE TABLE commands (
        command_id TEXT PRIMARY KEY,
        handled_json TEXT NOT NULL,
        dispatch_json TEXT
    );

    CREATE TABLE mailbox_delivered (
        event_key TEXT PRIMARY KEY,
        delivered_ordinal INTEGER NOT NULL
    );
    CREATE INDEX idx_mailbox_delivered_ord ON mailbox_delivered(delivered_ordinal);

    CREATE TABLE elicitations (
        elicitation_id TEXT PRIMARY KEY,
        request_json TEXT
    );

    CREATE TABLE native_agents (
        agent_id TEXT PRIMARY KEY,
        agent_json TEXT NOT NULL,
        replay_json TEXT
    );

    -- Ordered daemon outbox (original v1/v2 format, ordinal, digests, payload)
    CREATE TABLE outbox_events (
        ordinal INTEGER PRIMARY KEY,
        format INTEGER NOT NULL,
        previous_digest TEXT NOT NULL,
        digest TEXT NOT NULL,
        recorded_at_ms INTEGER NOT NULL,
        command_id TEXT,
        payload BLOB NOT NULL
    );

Implement **generic diff persistence** (`mj-worker/src/relay/db/diff.rs`) against one retained `Arc<RelaySnapshot>` (`committed: Arc<RelaySnapshot>`):
1. Both `persist_snapshot_diff(tx, prev: &RelaySnapshot, next: &RelaySnapshot)` and `load_snapshot(conn) -> Result<RelaySnapshot>` **destructure `RelaySnapshot` exhaustively WITHOUT `..`** (ignoring only the three explicitly documented legacy tombstones `command_ledger_seal`, `retained_command_receipts`, `cancelled_command_admissions`), so adding ANY field to `RelaySnapshot` causes an immediate compile error until mapped!
2. `persist_snapshot_diff` compares each singleton part (including `'mailbox_pending'`) and each keyed collection (`commands`, `mailbox_delivered`, `elicitations`, `native_agents`) between `prev` and `next` and executes SQL `INSERT OR REPLACE` / `DELETE` ONLY for changed parts and changed keys—**handlers NEVER write SQL!**
3. Under `#[cfg(test)]`, immediately after every `COMMIT` in `RelayDb::commit_batch`, call `load_snapshot(&self.conn)` and `assert_eq!(reloaded, *working_snapshot)` so EVERY test in the suite automatically proves zero fields were dropped or diverged!
4. **Group-commit & rollback semantics (NO SQLite `SAVEPOINT`s — A1-1):**
   - **Per op:** clone working `RelaySnapshot` before applying the op in memory; on per-op validation error, restore that pre-op clone (leaving earlier ops in the same batch intact, with negligible cost at ~20 ops/s!).
   - **Per batch:** execute **ONE** `BEGIN IMMEDIATE ... COMMIT` transaction writing `persist_snapshot_diff(tx, &self.committed, working)` plus the batch's `outbox_events` rows. On a pre-sync write error (`ENOSPC` / `SQLITE_FULL` / missing root dir), roll back the transaction, fail the batch's requests, and reset working memory to `(*self.committed).clone()`. On a failed `fsync` (`SQLITE_IOERR_FSYNC`), fail the batch and **stop the worker process** so restart recovers cleanly from the durable WAL prefix.
   - **Attach reads:** run strictly between batches against committed state so state and events always come from the same committed snapshot.

Implement the **identity-based authority table (Option (b) — A1-2)** in `open_or_migrate` (`mj-worker/src/relay/db/migrate.rs`, under exclusive `WorkerRootOwner`). During legacy import or seed init, compute `import_source_digest` (SHA-256 hex digest over the canonical source bytes: `relay-state.json` + journal tail bytes for legacy import, or `relay-seed.json` bytes for seed init) and commit it in `meta.import_source_digest` inside the same import transaction. On every open:

    relay.db     relay-state.json   seed/journal       Action
    complete     fence-stub (1036)  none               Open relay.db (normal steady state)
    complete     fence-stub (1036)  journal leftover   Open relay.db; finish removing leftover journal dir
    complete     absent             none               Open relay.db; rewrite fence-stub (safe: no newer old-worker state exists; any old-worker run writes a real relay-state.json or seed!)
    complete     real (<=36)        any                Compute source digest: if == meta.import_source_digest, interrupted cleanup -> keep relay.db & finish stub+cleanup; else STALE (post-downgrade!) -> delete relay.db* & re-import!
    complete     absent/stub        seed present       Compute seed digest: if == meta.import_source_digest, interrupted seed unlink -> keep relay.db & delete seed; else STALE (fresh restore!) -> delete relay.db* & init from seed!
    partial      real (<=36)        any                Interrupted legacy import: delete relay.db*, import legacy
    partial      absent/stub        seed present       Interrupted seed init: delete relay.db*, init from seed
    partial      absent             none               Interrupted brand-new init: delete relay.db*, initialize fresh relay.db + write fence-stub
    partial      fence-stub (1036)  none               Corrupt/incomplete DB with fence stub and no legacy source: refuse loudly
    absent       fence-stub (1036)  none               Database lost (stub present, DB missing, no seed): refuse loudly
    absent       fence-stub (1036)  seed present       Fresh restore over leftover stub: init relay.db from relay-seed.json (recording seed digest)
    absent       real (<=36)        any                First-time migration: import legacy into relay.db
    absent       absent             seed present       Fresh restore: init relay.db from relay-seed.json
    absent       absent             none               Brand-new session: initialize fresh relay.db + write fence-stub
    any          future (!=1036)    any                Refuse loudly (unknown newer schema)

For legacy import, load the snapshot + validated crash tail via the existing read-only legacy loader (preserving all original v1/v2 event digests and ALL 23 audited snapshot-only mutation categories: `relay.rs:1536,1627,1704,2013,2270`, `commands.rs:54,132,179,730,907,1035,1048,1138,2502,2695,2795`, `journal.rs:935,1359,1393,1574`, `requests.rs:546,728,761`, plus startup/seed fields at `relay.rs:1037,1373`), commit all tables + `migration_state = 'complete'` + `import_source_digest` in ONE SQLite transaction, run `PRAGMA wal_checkpoint(TRUNCATE)`, sync root dir, write the complete minimal valid `RelaySnapshot` downgrade-fence stub (`format_version: 1036`, all 15 required non-Option/non-default fields, zero unknown fields) to `relay-state.json`, and delete `relay-journal/` (or `relay-seed.json`):

    {"format_version":1036,"session_id":"migrated-to-relay-db","execution":"idle","latest_ordinal":0,"latest_digest":"","acknowledged_through":0,"acknowledged_digest":"","recovery_floor_ordinal":0,"recovery_floor_digest":"","config_options":[],"available_commands":[],"config":{},"queued_prompts":[],"handled_commands":{},"dispatches":{}}

Build a full vertical slice test in `mj-worker/src/relay/db/tests.rs`: test EVERY row of the authority table (including matching-digest interrupted cleanup vs differing-digest post-downgrade/restore, `partial | absent | none`, and `absent | fence-stub`), test all 23 snapshot-only mutations + crash-mid-migration retry, test ordered `pending_mailbox_events` front-insert/reorder round-trips, test per-op rollback + `ENOSPC` batch rollback + `fsync`-fatal + missing-root dir, and test the downgrade-fence stub against the previous release binary in an isolated instance. Run a **recorded one-off import check** against copies of real local worker roots from `~/.local/share/mjolnir/workers/` (recording counts and exact before/after `relay_state_digest` equality in `Artifacts and Notes`, NOT checking in a test with host paths!).


#### Milestone A2a: Storage engine swap under identical-event-stream + reload oracles (Wave 3 — after B3c, A0, and A1 land)


Swap `DurableRelay`'s persistence backend underneath `RelayWriter` to `RelayDb` (`relay.db`) while keeping the in-memory `RelaySnapshot` working model, `apply_relay_event`, and **100% identical event stream** (do NOT suppress any observations in A2a so the differential oracle stays exact and ordinal-bound checkpoint cuts stay untouched!).

Remove `#[cfg_attr(not(test), allow(dead_code))]` from `mod db;`. Inside `RelayWriter`, execute each drained batch of `RelayOp`s in one `RelayDb::commit_batch` transaction: apply in memory, persist diff via `persist_snapshot_diff` + append any `outbox_events`, update the retained `Arc<RelaySnapshot>` and published `Arc<DrainGateSnapshot>` once per op/batch after commit, and run `Vec<RelayEffect>` under the B3c non-blocking effect contract. Switch `Attach` replay (`mj-worker/src/relay/replay.rs`, `unix/requests.rs`) to read bounded 4 MiB pages from `outbox_events` on the exclusive connection between commits (deleting `DeferredRelayAttach`, `RelayReplayPlan`, `journal_generation`, `REPLAN_ATTEMPTS`). Update `mj-worker/src/worker_runtime/unix.rs:2226-2227`, `mj-worker/src/relay.rs:912`, `mj-worker/src/relay/inspect.rs` (read `relay.db` first, legacy fallback), and convert the **20 bucket-C direct-file tests** (listed in `.mj/agents/82a62eda3e5a9ef8bda038507657b027/stage-a-inventories.md:719-740`) to `RelayDb` inspection and SQLite fault injection.

Validate A2a with FIVE independent proofs: (1) all ~257 bucket-A behavioral relay tests passing unchanged WITH the `#[cfg(test)]` post-commit reload-equality oracle enabled on EVERY commit, (2) a differential dual-engine test executing a full session script on both JSONL and `relay.db` asserting identical ordinals, event digests, and `relay_state_digest`, (3) real local worker-root import comparisons, (4) downgrade-then-upgrade authority-table tests, and (5) an **isolated-instance end-to-end upgrade/downgrade test from the previous release binary** (mid-turn session with queued prompt, pending elicitation, unacked events, parked child, and in-place move hold -> upgrade -> idle worker replacement -> daemon restart -> Move -> suspend/resume -> downgrade refusal message!).


#### Milestone A2b: Pure in-memory dissolution of `apply_relay_event` (Wave 3 — after A2a)


Because `persist_snapshot_diff` handles all SQL automatically, dissolving `apply_relay_event` becomes a **pure in-memory refactor** (handlers mutate `self.snapshot` directly and emit their `RelayEvent` for `outbox_events` without writing a single line of SQL!). Dissolve `apply_relay_event` incrementally in four small reviewed commits (mailbox -> turn/commands -> elicitations/native session/config -> assessment/delegation/holds), verified at every step against the behavioral suite, the `#[cfg(test)]` post-commit reload-equality oracle, and the differential oracle.


#### Milestone A3: Delete legacy live WAL/snapshot code and quarantine `apply_relay_event` (Wave 3 — after A2b)


Delete live JSONL append, segment rotation/gzip sealing, manual write-failure truncation rollback (`journal.rs:1053-1134`), `persist_relay_snapshot`, `RelayReplayPlan`, `journal_generation`, and `observation_changes_state` (`mj-core/src/relay/snapshot/apply.rs:17-70`). Quarantine `apply_relay_event` and the read-only legacy journal tail parser strictly inside `mj-core/src/relay/legacy_apply.rs` and `mj-worker/src/relay/db/legacy_journal.rs`, reachable ONLY from `migrate.rs`, `inspect.rs` legacy fallback, and migration/projection-parity tests (`mj-transcript/src/projection/tests.rs:4140`). Retire the **41 bucket-B JSONL-engine-only tests** (moving legacy snapshot-upgrade / torn-tail-import fixtures into `relay/db/migrate.rs` tests and deleting dead segment-rotation / `RelayReplayPlan` / JSONL-truncation tests).


### Parallel Implementation Schedule (Disjoint Ownership per Wave)


    Wave 1 (in flight now — disjoint files, detached worktrees):
      - W1-B2:         mj-worker/src/relay.rs (sole owner!), relay/{commands,journal,reporting,checkpoint_hold,tests}.rs, unix/dispatch.rs (expiry timer), mj-core/src/relay.rs, mj-core/src/relay/snapshot/apply.rs
      - W1-B3-assess:  mj-core/src/assessment.rs ONLY

    Wave 2 (parallel detached worktrees immediately after B2 commits):
      - W2-B3ab:       B3a (view.rs lock-free drain gate via RelayGuard::drop) -> B3b (non-syncing Acknowledge + in-relay coalescing + 50 ms timer + clean-shutdown flush) — owns relay.rs, relay/view.rs, relay/requests.rs, relay/journal.rs, relay/commands.rs, worker_runtime/unix/requests.rs, worker_runtime/unix/dispatch.rs (50 ms timer), worker_runtime/unix.rs (clean-shutdown flush); MUST NOT change read-only snapshot/journal loader signatures shared by A0/A1!
      - W2-A0:         mj-core/src/relay.rs (RELAY_ROOT_ARTIFACTS incl. relay.db-journal) + new mj-worker/src/relay/inspect.rs + CLI wiring + subagent_park.rs, origin_delta.rs, restore.rs, worker_daemon.rs, process.rs, scripts/attention-live-corpus.py, tests/e2e/*.py
      - W2-A1:         mj-core/src/relay/snapshot.rs (PartialEq / exhaustive destructure helper) + new mj-worker/src/relay/db/{mod,schema,diff,migrate,tests}.rs (single 1-line `mod db;` added cleanly when merging into master!)

    Wave 3 (sequential integration on master after Wave 2 merges):
      - Milestone B3c: RelayWriter thread + typed RelayOp + non-blocking effect contract (124 verified sites)
      - Milestone A2a: SQLite storage swap + differential/reload oracles + isolated previous-release upgrade/downgrade test
      - Milestone A2b: Pure in-memory dissolution of apply_relay_event (4 small commits)
      - Milestone A3:  Delete live JSONL/gzip/snapshot code + quarantine legacy_apply.rs


## Concrete Steps


All Cargo invocations use `/home/jonathan/.local/share/mbx/bin/cargo`; integration tests run outside the restricted sandbox.

    # Wave 1
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-core assessment
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-core relay::snapshot
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime mailbox
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime checkpoint_hold
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime reporting
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime relay_timing_persistence_counters
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-transcript projection
    /home/jonathan/.local/share/mbx/bin/cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-transcript --all-targets -- -D warnings

    # Wave 2 (B3a, B3b, A0, A1)
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime drain_gate
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime coalesc
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime inspect_root
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime relay::db::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller subagent_park
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-checkpoint restore
    /home/jonathan/.local/share/mbx/bin/cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-controller -p brokk-mj-checkpoint -p brokk-mj-targets -p brokk-mj-worker-staging --all-targets -- -D warnings

    # Wave 3 (B3c, A2a, A2b, A3)
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime relay::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-worker-runtime worker_runtime::relay_tests
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-session-runtime worker_client::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-controller lifecycle::
    /home/jonathan/.local/share/mbx/bin/cargo test -p brokk-mj-daemon daemon::tests::
    /home/jonathan/.local/share/mbx/bin/cargo clippy -p brokk-mj-core -p brokk-mj-worker-runtime -p brokk-mj-session-runtime -p brokk-mj-controller -p brokk-mj-daemon --all-targets -- -D warnings
    /home/jonathan/.local/share/mbx/bin/cargo fmt --all -- --check

After every push to `master`, check `gh run list --branch master --workflow CI --limit 3`. After Milestone A2a/A3 land, dispatch `nightly.yml` on `master` to validate macOS and Windows SQLite locking and upgrade lanes.


## Validation and Acceptance


Acceptance requires concrete behavioral and fault-injection proofs at every milestone:

For **Stage B (B1–B3c)**: (1) B1 (verified on `master`) records hook spans and worker persistence counters; (2) B2 `claude_and_codex_drain_mailbox_performs_zero_disk_writes` proves 0 `drain_mailbox_persists` and 0 journal writes for Claude/Codex empty and non-empty drains, central append-point lease exclusion, Codex non-parent partitioning, `ClearContext` lease clear, steering-only reportability guard, `ReadCheckpointMailbox` non-duplication, expiry-timer wake, and legacy v35 lease replay; (3) B3-assess (`acca4198d`, verified on `master`) proves `a` × 6,145 + `b` × 10 (omitted count `11`) and multi-byte UTF-8 boundary invariance; (4) B3a `injected_sync_stall_does_not_block_empty_claude_or_codex_hook` holds an injected sync stall on a latch and asserts empty Claude and Codex `DrainMailbox` return while the latch is still held; (5) B3b `acknowledge_defers_persistence_and_coalescing_ignores_attach` proves `Acknowledge` performs 0 standalone snapshot persists, GC never passes `durable_acknowledged_through`, clean shutdown flushes both ack frontier and buffered text, 100 rapid `AgentMessageChunk`s coalesce cleanly without reordering boundaries, and `Attach` never triggers an early coalescing flush; (6) B3c proves all 124 sites operate cleanly over `RelayWriter` with effects running in op order strictly before reply and next op.

For **Stage A (A0–A3)**: (1) A0 tests verify shared `RELAY_ROOT_ARTIFACTS` (incl. `relay.db-journal`), pure read-only `inspect-root` holding `worker.lock` for the full read (never upgrading v35 -> v36), live-root refusal (`root_in_use_by_live_worker`), own-build binary preference + version-gated fence-aware fallback treating `format_version > supported` as unknown (never empty), `subagent_park.rs` non-dead-end unknown handling, and all converted controller/script/e2e readers; (2) A1 tests verify every row of the Option (b) digest-based `open_or_migrate` authority table (matching-digest interrupted cleanup vs differing-digest post-downgrade/restore, `partial | absent | none`, `absent | fence-stub`), all 23 snapshot-only mutations + crash tail, ordered `pending_mailbox_events` front-insert/reorder round-trips, pre-op clone rollback + `ENOSPC` batch rollback + `fsync`-fatal worker stop, `self.root.is_dir()` missing-root error parity, downgrade-fence refusal by the previous release binary, plus a recorded one-off local worker-root import check in `Artifacts and Notes`; (3) A2a passes all ~257 behavioral relay tests with `#[cfg(test)]` post-commit reload full-struct equality enabled on EVERY commit, passes the dual-engine differential oracle, AND passes the isolated-instance end-to-end upgrade/downgrade test from the previous release binary (mid-turn session with queued prompt, pending elicitation, unacked events, parked child, and move hold -> idle replacement -> daemon restart -> Move -> suspend/resume -> downgrade refusal); (4) A2b and A3 preserve all behavioral, reload-equality, and migration proofs with zero live calls to `apply_relay_event`.


## Idempotence and Recovery


Milestone B2 advances `RELAY_STATE_VERSION` from `35` to `36`; because `DurableRelay::open` rewrites v35 snapshots to v36 on startup (`mj-worker/src/relay.rs:963-975,1526-1549`), **B2 is a one-way format upgrade** (not independently revertible once opened).

Milestone A1/A2a migration is strictly idempotent via the digest-based `open_or_migrate` authority table (Option (b)): legacy `relay-state.json` and `relay-journal/` stay untouched until the single SQLite import transaction commits `migration_state = 'complete'` and `import_source_digest`, making cleanup ordering non-load-bearing. If power loss or crash resurrects the same legacy file or seed after import, its digest matches `meta.import_source_digest`, so `open_or_migrate` keeps `relay.db` and finishes cleanup without discarding newer work. Conversely, if a downgrade cleans JSON + stub and runs an older worker beside `relay.db`, the newer `relay-state.json` or `relay-seed.json` has a different digest, so `open_or_migrate` discards the stale `relay.db*` and re-imports cleanly.


## Artifacts and Notes


SQLite 3.54.1 exclusive-mode filesystem spike results (2026-12-03, `synchronous = FULL`, 200 single-row autocommit inserts per run; all 12 runs: `shm_seen = []`, `SQLITE_BUSY` on competing reader/writer, 100/100 `SIGKILL` rows + `integrity_check = ok`, `directory_recreated = false`, `unlinked_commit = OK`):

    Filesystem            WAL p50 / p99         DELETE p50 / p99       TRUNCATE p50 / p99
    ext4 (/home NVMe)     0.40 ms / 0.77 ms     0.99 ms / 1.67 ms      1.41 ms / 3.21 ms
    ZFS (/tmp)            0.005 ms / 0.011 ms   0.009 ms / 0.020 ms    0.013 ms / 0.117 ms
    Podman overlay*       0.007 ms / 0.020 ms   0.017 ms / 0.031 ms    0.025 ms / 0.097 ms
    fuse-overlayfs        0.041 ms / 0.080 ms   0.077 ms / 0.133 ms    0.064 ms / 0.280 ms
    NFS (/nfs/morannon)   read-only mount — untested (requires writable NFS verification)
    (* Podman rootless overlay mounts with fsync=volatile; process-crash tested, not power-loss.)

Baseline `#1732` hook timing (39,884 local Claude `PostToolBatch` runs) and local snapshot sizes (816 workers: p50 39 KB, p99 313 KB, max 405 KB) remain in `#1732` and earlier notes; Milestone B1 (`edc7cc5ca`) now records comparable spans for Claude, Codex, and Antigravity in `<root>/mailbox-hook-timing.jsonl`.

Milestone A1 one-off real-root import probe (2026-12-04, temporary copies of 15 stopped worker roots out of 779 stopped roots observed on this host covering every format version present on disk: `v15` [6], `v19` [12], `v20` [64, incl. 1 unpersisted journal crash tail], `v21` [52], `v22` [4], `v23` [6], `v24` [66], `v25` [6], `v26` [29], `v27` [152], `v28` [138], `v29` [153], `v32` [9], `v35` [82]; 15/15 passed in 2.94 s with exact full-struct SQLite round-trip equality and exact canonical `relay_state_digest` equality against `DurableRelay::open` after applying post-load startup recovery events; probe test deleted before commit):

    Version   Latest  Ack     StartupEv  Outbox  StateDigest
    v15       7391    7390    1          0       452d761ffe4f
    v19       9647    9646    1          0       6311a4be5496
    v20       77537   77536   1          0       1ab0c448661f
    v20-tail  15136   15132   0          4       ff31aaf36e17
    v21       4816    4815    1          0       ed7fb54cc9ac
    v22       4511    4510    1          0       5bea0ad7851d
    v23       1046    1045    1          0       83651cf5c4f1
    v24       19222   19221   1          0       badb1ddc61ee
    v25       2384    2383    1          0       aae14c780d87
    v26       17706   17705   1          0       4be1a95fc9b2
    v27       3488    3487    1          0       76cbeca67af5
    v28       4544    4542    0          2       70638e696f01
    v29       4016    4015    1          0       0d85eabe61cf
    v32       23325   23324   1          0       96ef7164ec1c
    v35       34779   34778   1          0       c40b1b6f7ad7

Milestone A2a validation summary (2026-12-04, `#[cfg(test)]` post-commit SQLite reload full-struct equality active on every commit):

    Suite / Proof                                                          Result
    brokk-mj-worker-runtime relay::                                        495 passed, 0 failed, 1 ignored (incl. db:: 35/0, inspect:: 7/0)
    brokk-mj-worker-runtime worker_runtime::relay_tests::                  162 passed, 0 failed, 1 ignored (incl. live-recording concurrency test unchanged)
    brokk-mj-worker-runtime worker_runtime::unix::                         77 passed, 0 failed, 0 ignored
    dual_engine_differential_session_lifecycle_matches_exact_digests...    PASSED (identical ordinals, event digests, and relay_state_digest)
    cargo clippy -p brokk-mj-worker-runtime --all-targets -- -D warnings   0 warnings, 0 errors
    Isolated v2.81.1 legacy JSONL (v35) -> A2a upgrade/downgrade e2e       6/6 checks passed (20 v35 events -> pre-migration inspect -> live migration preserving store_id/hold/mailbox/digests through ordinal 33 -> 0o500 read-only inspect-root -> v2.81.1 refusal on schema 1036 -> clean A2a reopen)


## Interfaces and Dependencies


Uses only existing workspace dependencies (`rusqlite` 0.43 bundled SQLite 3.54.1 in `mj-worker/Cargo.toml:26`, `tokio`, `serde`, `serde_json`, `sha2`, `anyhow`, `tracing`). No new crates or third-party dependencies.

In `mj-core/src/relay.rs` (Milestone A0):

    pub const RELAY_ROOT_ARTIFACTS: &[&str] = &[
        RELAY_STATE_FILE,
        RELAY_JOURNAL_DIR,
        RESTORED_RELAY_SEED_FILE,
        RELAY_DB_FILE,
        RELAY_DB_WAL_FILE,
        RELAY_DB_SHM_FILE,
        RELAY_DB_JOURNAL_FILE,
    ];

In `mj-worker/src/relay/view.rs` (Milestone B3a):

    pub(crate) struct DrainGateSnapshot {
        pub(crate) harness: HarnessKind,
        pub(crate) native_session_id: Option<String>,
        pub(crate) delivery_mode: MailboxDeliveryMode,
        pub(crate) has_pending_any: bool,
        pub(crate) has_pending_non_parent: bool,
        pub(crate) has_hook_eligible_steer: bool,
    }

    /// Single pure predicate shared by lock-free DrainMailbox fast path and commands.rs.
    pub(crate) fn drain_needs_lock(
        gate: &DrainGateSnapshot,
        hook_event: &str,
        conversation_id: Option<&str>,
    ) -> bool;

In `mj-worker/src/relay/writer.rs` (Milestone B3c):

    /// Non-blocking effects executed strictly by the serialized RelayWriter thread
    /// in op order BEFORE sending the op's reply and BEFORE the next op or batch.
    pub(crate) enum RelayEffect {
        SendLiveBaseline { responder: oneshot::Sender<LiveBaselineCut>, cut: LiveBaselineCut },
        PublishAcpReadiness(i64),
        SyncTurnContext(TurnContextUpdate),
        EmitJevDiagnostic(JevDiagnosticRecord),
        SpawnQuestionLocator(QuestionLocatorRequest),
        RecordStartupStep(StartupStep),
        AckGoalResume { responder: oneshot::Sender<Result<()>>, result: Result<()> },
        CancelPromptTurn(CancelPromptTurnAction),
        PublishAcceptedConfig(AcceptedConfigUpdate),
        PublishStartedStatus(StartedStatusUpdate),
        CancelPreparation,
    }

In `mj-worker/src/relay/db/mod.rs` (Milestone A1):

    pub(crate) struct RelayDb {
        root: PathBuf,
        conn: rusqlite::Connection, // locking_mode = EXCLUSIVE, journal_mode = WAL, synchronous = FULL
        committed: Arc<RelaySnapshot>,
    }

    impl RelayDb {
        pub(crate) fn open_or_migrate(root: &Path, session_id: &str) -> Result<(Self, RelaySnapshot)>;

        /// Commits a batch in ONE BEGIN IMMEDIATE transaction (per-op rollback uses pre-op working clones).
        /// Persists via exhaustive generic diff against `self.committed` (zero SQL in handlers).
        /// In #[cfg(test)], reloads after COMMIT and asserts full-struct equality with working memory.
        pub(crate) fn commit_batch(
            &mut self,
            working: &RelaySnapshot,
            new_outbox_events: &[RelayEvent],
        ) -> Result<u64, RelayCommitError>;

        pub(crate) fn read_outbox_page(
            &self,
            after_ordinal: u64,
            after_digest: &str,
            byte_budget: usize,
        ) -> Result<RelayOutboxPage>;
    }

    pub(crate) enum RelayCommitError {
        /// Pre-sync write error (e.g. ENOSPC) or missing root dir: rolled back; restore working memory from `committed`.
        WriteRolledBack(anyhow::Error),
        /// Failed fsync: fail batch and stop worker process so restart recovers from durable prefix.
        FsyncFatal(anyhow::Error),
    }
