# Project-memory compressed seed and negotiated relay delta sync

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document lives at `.agents/plans/project-memory-delta-sync.md` in the Mjolnir repository and must be maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

When a project accumulates hundreds or thousands of shared project-memory Markdown files (observed on `bifrost-dev`: 1,790 files, 18.9 MB raw, 20.3 MB uncompressed tar), Mjolnir currently moves the entire tree twice over slow WAN links. On every sub-agent wake (`Unpark`), `install_memory_seed` streams a 20.3 MB uncompressed tar inside the shared 600-second wall-clock unpark deadline. During live per-turn synchronization, whenever the worker's baseline differs from the daemon's canonical version (even when the worker made zero local edits, because another concurrent session wrote one note), the worker serializes and uploads two complete gzip-and-base64-encoded trees (`base` and `replica`, roughly 19.5 MB combined) and receives one complete merged tree back (roughly 9.8 MB), double-base64-encoded across chunked relay frames.

After this change, two user-visible improvements hold without changing project-memory merge semantics or breaking older live workers:

1. `install_memory_seed` runs outside the 600-second operation wall-clock deadline (pausing the shared deadline while governed by the daemon's existing byte-progress stall watcher on `Create` and `Unpark`) and compresses its stdin over SSH using Mjolnir's existing `gzip_ssh_stdin()` stream wrapper (roughly 20.3 MB down to 7.8 MB on `bifrost-dev`, and a raw no-op on local targets).
2. Workers and daemons speaking relay protocol `110` (`RELAY_PROJECT_MEMORY_DELTA_PROTOCOL`) negotiate project-memory turn sync using per-file SHA-256 manifests and single-base64 gzip-compressed deduplicated blob batches. Pure pulls (worker `base == replica`, only canonical changed) upload zero file contents and download only the files added or changed by canonical since `base`. Dirty pushes upload only the minimal set of file contents actually needed by three-way merge (never stale `base` blobs for untouched paths!) and download only the merged files not already present in the worker's frozen `{base U replica}` union.

Success is observable by running targeted `cargo test` suites covering seed deadline exclusion, `>64 KiB` SSH gzip seed roundtrip, protocol-110 delta sync (pure pull, dirty push with concurrent canonical edits, deletions, path collisions, CAS retry, interruption/absorption recovery, dirty delivery re-snapshot, large `>64 KiB` multi-page batches, Windows-shared `unix/requests.rs` code, and protocol-109/99 backward compatibility), followed by pushing to `origin/master` and installing with `scripts/install.sh`.

## Progress

- [x] (2026-12-08 03:43Z) Milestone 1a: Wrapped `install_memory_seed` in `targets::WithoutDeadline::new(executor).execute_with_stdin(...)` with a 512 KiB delayed-stdin regression test (`9cbbb1af7`), overrode round-1 review P2 on the shared post-`StdinFinished` `Unpark` stall watcher, and filed `BrokkAi/mjolnir#1840`.
- [x] (2026-12-08 03:55Z) Milestone 1b: Added `.gzip_ssh_stdin()` to `install_memory_seed` (`860f55737`) after merging upstream `4cd97f10d` (`a6551af06`).
- [x] (2026-12-08 04:54Z) Milestone 1c: Replaced the 1-byte `RecordedSeed` flag-only unit test in `mj-worker-staging/src/worker_binary/project_memory.rs` with `ShimSsh` `>64 KiB` compressed-SSH roundtrip + half-stream truncation check, and added a final `.memory-seed-complete` tar sentinel checked and removed before publishing.
- [x] (2026-12-08 04:54Z) Milestone 2a: Added per-file SHA-256 manifest, blob-batch, shared `decide_path`/`merge_paths` + predicate-driven `resolve_path_collisions`, and `manifest_version` in `mj-core/src/project_memory.rs`, plus protocol `110` (`RELAY_PROJECT_MEMORY_DELTA_PROTOCOL`) wire types, frame-budget `project_memory_read_blobs_max_digests`, and gating ahead of the 99/59 arms in `mj-core/src/relay.rs` and `mj-core/src/relay/protocol.rs`.
- [x] (2026-12-08 04:54Z) Milestone 2b: Implemented volatile `frozen_turn` retention and clearing, `BeginTurnManifest`, `ReadTurnBlobs`, and `DeliverDelta` in `mj-worker/src/worker_runtime/unix/requests.rs` (shared by Unix and Windows workers), plus quiescence test coverage in `mj-worker/src/worker_runtime/unix.rs` and routing in `mj-worker/src/relay/requests.rs`.
- [x] (2026-12-08 04:54Z) Milestone 2c: Implemented protocol-110 client helpers in `mj-session-runtime/src/worker_client/*`, manifest-based `replica_change_notice` (`manifest_version` dedupe key) in `mj-session-runtime/src/project_memory_merge.rs`, and `sync_turn_project_memory_delta` (reusing `fetched_blobs` across CAS retries; protocol `< 110` whole-tree fallback preserved) in `mj-session-runtime/src/session_manager/standalone.rs`.
- [x] (2026-12-08 04:54Z) Milestone 2d: Added targeted unit and real-worker end-to-end tests (`mj-session-runtime/src/session_manager/memory_delta_tests.rs`). Passed all targeted filters (`staging project_memory: 9`, `core project_memory: 31`, `core manifest: 3`, `core relay: 40 + 1 ignored`, `core project_memory_delta_tests: 2`, `worker project_memory: 41`, `worker turn_memory: 1`, `worker delta: 4`, `worker quiesc: 39`, `session project_memory: 16`, `session turn_memory: 1`, `session delta: 6`), full `--lib` (`core 1122`, `worker-staging 162`, `session-runtime 338`, `worker 1390` + 1 unrelated pre-existing flake `harness_launch_resolves_empty_path_entry_in_bridge_cwd` that passed 3/3 isolated and on stashed baseline), `clippy --all-targets -- -D warnings` on all four crates, `cargo fmt --all --check`, and `cargo check --workspace --all-targets`.
- [ ] Milestone 3: Commit, merge upstream `origin/master`, pass `mj-review` cleanly, push to `origin/master`, file deferred issue for skipping redundant `Unpark` seeds when a replica is verified intact, and install via `scripts/install.sh`.

## Surprises & Discoveries

- Observation: `execute_with_stdin_without_deadline` alone drops the deadline on the single subprocess but does not pause the shared `ProcessDeadline`, so post-seed steps (`worker start`, readiness) would immediately expire after a transfer longer than 600 s.
  Evidence: `mj-worker-staging/src/worker_binary/{profile_transfer.rs:152,store.rs:916,install.rs:2203}` all wrap `executor` in `targets::WithoutDeadline::new(executor)`. Verified by `install_memory_seed_outlives_and_does_not_spend_the_operation_deadline` in commit `9cbbb1af7`.
- Observation: `mj-core` relay protocol version at HEAD is `109` (`RELAY_PEER_DELIVERY_EVIDENCE_PROTOCOL`), not `59` (which introduced paged transfers).
  Evidence: `mj-core/src/relay.rs:290-291`.
- Observation: `mj-worker/src/worker_runtime/unix/requests.rs` is compiled unconditionally on both Unix and Windows despite the directory name.
  Evidence: `mj-worker/src/worker_runtime.rs:447`.
- Observation: In `mj-core/src/project_memory.rs:85-153` (`merge_trees`), a path `p` where `base[p] == replica[p]` always evaluates to `canonical[p]` (filtered by `is_memory_document`), and even edit-over-delete `(Some(_), None, Some(replica))` never inspects `base[p]`'s bytes. Likewise `resolve_path_collisions` (`:158-174`) only checks `replica.files.contains_key(...)`, and `replica_change_notice` (`mj-session-runtime/src/project_memory_merge.rs:464-499`) only checks path and content equality.
  Evidence: Reading those exact functions shows we never need to request `base[p]` for unchanged paths, deletions, or edit-over-delete; we only need `base[p]` when all three sides exist and have three pairwise distinct digests.
- Observation: `ProjectMemoryWireTree` currently double-base64-encodes gzipped JSON (gzip -> base64 string inside JSON -> base64 chunk inside `SnapshotPage`/`AppendUpload`), inflating payloads by ~1.33x on top of transport chunk base64. Paging raw gzipped JSON bytes directly inside protocol-110 transfers avoids the inner base64 layer cleanly.
  Evidence: `mj-core/src/relay/protocol.rs:168-181` combined with `FrozenSnapshotDownload` / `AppendUpload` base64 chunking (`mj-session-runtime/src/worker_client/relay.rs:776,869`).
- Observation: `Unpark` (`RefreshProfileOnly`) calls `install_memory_seed` unconditionally even when the target already has a healthy replica and baseline; the worker then retires the seed unused.
  Evidence: `mj-controller/src/controller/subagent_park.rs:706-722`, `mj-worker-launch/src/worker_launch.rs:499-554`, `mj-worker/src/worker_runtime/project_memory.rs:254-295`. Unconditionally skipping seed upload is unsafe when a replica is absent or profile identity swapped; that optimization is explicitly deferred to its own issue rather than bundled here.
- Observation: `CommandActivity::StdinFinished` removes `stream_id` from `operation.progress.streams` on local pipe EOF, leaving post-EOF target exit unbounded on `Unpark` across all four `WithoutDeadline` streaming callers.
  Evidence: `mj-daemon/src/daemon/views.rs:651-655,738-745`. Tracked separately in `BrokkAi/mjolnir#1840`.
- Observation: GNU `tar` 1.35 exits `0` when its input stream terminates cleanly between archive entries, so a gzip stream truncated mid-transfer published a partial seed directory before gzip reported its decompression error.
  Evidence: Caught by the new `ShimSsh` half-wire truncation test in Milestone 1c (`mj-worker-staging/src/worker_binary/project_memory.rs`). Fixed by appending a final zero-byte `.memory-seed-complete` tar entry (`SEED_COMPLETE_MARKER`) and having the target shell script refuse publication if absent and delete it before moving `$tmp` to `$1`.
- Observation: Parallel diagnosis of `bifrost-dev` project memory showed canonical `commit_canonical` rewrites `memory.json` and calls `clear_render` + full `render_memory_tree` on every pull-only `absorbed` commit, and `CanonicalMemory.absorbed` grows unboundedly (`5,877` entries).
  Evidence: Tracked separately in `BrokkAi/mjolnir#1847` (daemon disk/render overhead; separate from wire delta sync).
- Observation: Upstream `d45614e51` (`RELAY_GITHUB_QUERY_MATCH_PROTOCOL = 110`) merged while this plan was paused at Round 3 (`c95bfa8ef`), so `RELAY_PROJECT_MEMORY_DELTA_PROTOCOL` was bumped to **`111`** during the final merge (`RELAY_PROJECT_MEMORY_DELTA_PROTOCOL - 1` legacy tests now exercise `110`).
  Evidence: `mj-core/src/relay.rs`, `mj-core/src/relay/protocol.rs`.
- Observation: Round-5 review flagged cross-daemon abrupt-`SIGKILL` delayed-publish sweeping across different random `boot` IDs (unreachable under graceful daemon handoff, which drains lifecycle admissions before starting the replacement daemon; total ordering without wall clocks requires a persistent SQLite counter).
  Evidence: Tracked separately in `BrokkAi/mjolnir#1863` and overridden on `c0e0c6cfd` (`review-group-fa1f01e4287d29a2e841e00942c6efda`).
- Observation: Workers only accept requests matching their own exact negotiated `RELAY_PROTOCOL_VERSION` (`relay_protocol_rejection` in `mj-core/src/relay/protocol.rs`), so protocol-111 vs `< 111` gating is client-side (`supports_project_memory_delta` + `supported_at`).
  Evidence: Verified by `a_protocol_109_worker_is_never_sent_a_delta_request` and the `minimum_protocol` unit test.

## Decision Log

- Decision: Skip `rsync` CLI, `librsync`, `fast_rsync`, `librsync_oxide`, and Git for live turn synchronization; implement negotiated `(relative_path, sha256)` whole-file deltas over the existing relay protocol.
  Rationale: `librsync`/`fast_rsync` provide only single-file rolling-checksum deltas (no directory sync, transport, or merge), and project memory consists of small UTF-8 Markdown files where skipping unchanged files eliminates >99% of bytes when 1-3 notes change. `rsync` CLI cannot natively cross container boundaries, native Windows workers, or concurrent three-way CAS/handout semantics. Mjolnir already owns three-way line merging, utility-model conflict resolution, CAS commits, absorption handouts, and chunked relay paging.
  Date/Author: 2026-12-08 / coordinator (approved by user).
- Decision: Use exact per-path minimal-blob selection (one unified predicate for both pure pull and dirty push) rather than fetching every digest in `base U replica` absent from `canonical`.
  Rationale: On a busy project where 20 peer sessions edit unrelated files, a worker that edits one file would otherwise upload hundreds of stale `base` blobs only for three-way merge to discard them in favor of `canonical`. With the exact per-path predicate, pure pull automatically requests zero blobs and dirty push requests only modified/conflicting blobs, while producing bit-for-bit identical `TreeMerge` output to `merge_trees`.
  Date/Author: 2026-12-08 / coordinator.
- Decision: Encode protocol-110 manifests, blob batches, and delivery deltas as raw `flate2` gzipped JSON bytes inside existing `FrozenSnapshotDownload` / `BeginUpload` + `AppendUpload` + `CommitUpload` framing (reusing all existing chunk sizing, strict offset checks, cancellation, replica-identity binding, and abort logic).
  Rationale: Reuses the single proven paging primitive with zero double-base64 overhead and minimal new wire variants (`BeginTurnManifest`, `ReadTurnBlobs`, and `DeliverDelta`).
  Date/Author: 2026-12-08 / coordinator.
- Decision: Keep `frozen_turn` volatile and scoped strictly to one relay connection, leaving the worker's durable `Record` as the sole crash-recovery authority.
  Rationale: Preserves existing interruption safety (`finish_incoming`, `absorbed` handout promotion, dirty-delivery re-snapshot, reload identity checks) with zero on-disk schema migration or second source of truth.
  Date/Author: 2026-12-08 / coordinator.
- Decision: Derive `ReadTurnBlobs` request batch size from the exact relay frame budget helper in `mj-core/src/relay/protocol.rs` instead of a fixed constant cap.
  Rationale: Follows repository policy against speculative hardcoded limits while guaranteeing large cold diffs never exceed the relay frame limit.
  Date/Author: 2026-12-08 / coordinator.
- Decision: Share `decide_path`/`merge_paths` across `merge_trees`, `merge_trees_with_manifests`, and `missing_turn_merge_digests`, and use a manifest-domain `manifest_version` hash for the internal `replica_change_notice` dedupe key on protocol 110.
  Rationale: Guarantees by construction that full-tree merge, manifest merge, and blob selection cannot diverge, and avoids requiring the daemon to hold full replica file contents solely for an internal notice dedupe key (no wire change).
  Date/Author: 2026-12-08 / implementer + coordinator.
- Decision: Append `.memory-seed-complete` (`SEED_COMPLETE_MARKER`) as the final tar entry of `install_memory_seed` and fail closed on the target if missing, deleting it prior to atomic swap.
  Rationale: Prevents GNU `tar` from exiting `0` and publishing a truncated seed directory when an SSH gzip pipe cuts between archive entries.
  Date/Author: 2026-12-08 / implementer + coordinator.
- Decision: Split `install_memory_seed` into a single shared two-phase `stage -> publish` protocol (matching `store.rs` and `install.rs`), restoring `.gzip_ssh_stdin()` on `stage` (under `WithoutDeadline`) and publishing via `executor.execute` under the normal operation deadline, with `executor.execute_cleanup` discarding only the attempt's own staging directory on any stage or publish failure. (Supersedes the Round-2 `gzip -d > "$tmp.tar"` single-command staging experiment in `9ef695347`.)
  Rationale: Round-2 review caught that outer `.gzip_ssh_stdin()` checks `gzip -d` after a single-command inner `rm -rf`/`mv`; Round-3 review caught that moving `gzip -d > "$tmp.tar"` inside the target script adds a `gzip` binary requirement inside SSH container images (`SshPodman`/`SshDocker`) and keeps an extra uncompressed tar copy on disk; Round-4 review caught that an unconditional sweep in Step 1 lets a delayed cancelled stage delete its retry's completed staging dir before failing. Two-phase stage + publish with `.gzip_ssh_stdin()` and clock-free `(boot, seq)` ordering (16-hex `getrandom` process `boot` id + 1-based `AtomicU64` `seq`, highest published `<boot> <seq>` recorded in place inside existing `.memory-seed.lock`) keeps `gzip -d` on the SSH host, streams directly into `tar -xf -` with zero `$tmp.tar`, verifies full gzip trailer/CRC before `publish` runs, uses one shared path across SSH and local targets, sweeps only strictly older same-boot attempts during `stage`, and sweeps other-boot/legacy plus `seq <= ours` after `mv` during `publish`. Approved as Option A by user (`2026-12-08 15:28Z`).
  Date/Author: 2026-12-08 / coordinator + implementer (user approved Option A).

## Outcomes & Retrospective

To be completed after Milestone 3 finishes.

## Context and Orientation

Mjolnir is a Rust workspace with two planes: the daemon/controller (`mj-daemon`, `mj-controller`, `mj-session-runtime`, `mj-worker-launch`, `mj-worker-staging`) is the control plane holding canonical project memory (`CanonicalMemory` on disk under the daemon's data directory), and each session's worker (`mj-worker`) is the data plane holding a private replica directory (`memory.root`) plus durable turn-sync metadata (`Record { base, base_version, handout, incoming }`). Shared types and wire codecs live in `mj-core`.

In this repository, a `ProjectMemorySnapshot` (`mj-core/src/project_memory.rs:27`) is a sorted map `files: BTreeMap<String, String>` from validated relative virtual path (UTF-8, forward-slash separated, no traversal, checked by `validate_virtual_path` at line 1805) to UTF-8 file content. `TreeVersion` (`mj-core/src/project_memory.rs:41`) is a domain-separated SHA-256 hex digest over all sorted `(path, content)` pairs.

Turn synchronization uses a dedicated Bulk-lane relay connection opened by the daemon to the worker. Before protocol `110`, `sync_turn_project_memory` (`mj-session-runtime/src/session_manager/standalone.rs:1680-1786`) runs the following loop:

1. Read `CanonicalMemory` (`tree`, `version`, `absorbed` map of `session_id -> handout_id`).
2. Send `ProjectMemoryTransferAction::BeginTurnSnapshot { absorbed, head_version }` (`mj-core/src/relay/protocol.rs:249`).
3. On the worker (`mj-worker/src/worker_runtime/unix/requests.rs:967-1007`), if any tool is in flight (`!tools.is_empty()`), reply `Busy`. Otherwise call `crate::worker_runtime::project_memory::snapshot(memory, absorbed, head_version)`, which finishes any pending `incoming` delivery, promotes a previously absorbed handout, returns `None` (`InSync`) when `replica == base && base_version == head_version`, or freezes and durably records `(base, id, tree)`.
4. Previously, the worker serialized BOTH full `base` and full `tree` as `ProjectMemoryTurnSnapshot` into `ActiveProjectMemoryTransfer::Download` and served base64 pages via `ReadSnapshotPage`.
5. The daemon merged `(base, canonical.tree, replica)` via `ConflictResolutionSession::merge_turn_tree` (which calls `mj_core::project_memory::merge_trees` and runs the optional utility-model conflict resolver), committed `(merged, handout_id)` with `commit_canonical` using optimistic CAS (`SwapOutcome::Swapped` vs `SwapOutcome::Changed`), and uploaded the entire `merged` tree via `BeginUpload { kind: Deliver { id, version }, total_bytes }` + `AppendUpload` + `CommitUpload`.
6. On `CommitUpload`, the worker called `crate::worker_runtime::project_memory::deliver(memory, &id, tree, version, tools)` (which persists `incoming` before touching the replica directory, reconciles concurrent live edits, updates `Record`, and returns `Delivered | Dirty | Stale | Busy`). If `Dirty` on the first round, the daemon ran one more `'snapshot` loop. If `Delivered`, the daemon computed `replica_change_notice` and enqueued a session notice when the replica actually changed.

Relay wire versions live in `mj-core/src/relay.rs:260-292`. Every `RelayRequest` maps to a minimum protocol version in `RelayRequest::minimum_protocol` (`mj-core/src/relay/protocol.rs:1019-1029`). All transfer enums carry `#[serde(deny_unknown_fields)]`, so a controller must NEVER emit a protocol-110 variant to a worker whose negotiated `protocol_version < 110`. The worker's `Hello` pins its exact `RELAY_PROTOCOL_VERSION`, and older live workers remain attached across daemon upgrades until idle replacement.

Important toolchain note: check if the checkout uses `mbx` before running Cargo commands; do not redirect build output into `/tmp`, and report exact per-filter test counts.

## Plan of Work

### Milestone 1c: Real SSH gzip seed test in `mj-worker-staging/src/worker_binary/project_memory.rs`

Replace the 1-byte `RecordedSeed` flag-only unit test (added in `860f55737`, lines 450-514) with a tricky-condition integration test that drives `install_memory_seed` with a `>64 KiB` seed (for example 256 KiB of compressible Markdown plus a quoted path containing spaces) through a real SSH-locator `CommandSpec` executed against a fake local `ssh` shim executable (or using `mj_core::targets`'s real `gzip_ssh_stdin` execution path, mirroring `mj-core/src/targets.rs:5450` `ssh_gzip_roundtrip_and_refusal_preserve_large_input`). Verify that the wire stream received by the shim is valid gzip smaller than the raw tar, that executing the wrapped remote shell command extracts the exact `>64 KiB` files into `destination`, and that a truncated/corrupt gzip stream fails closed without publishing a partial directory at `destination`. Do not add `// Hard-won:` to this test (it covers the new compression feature, not a post-merge defect).

### Milestone 2a: Core manifest/merge helpers and protocol-110 wire contract

In `mj-core/src/project_memory.rs`:

1. Add `pub fn file_content_digest(content: &str) -> String`, computing a lowercase 64-hex SHA-256 of `content.as_bytes()` using `sha2::Sha256` and `crate::hex::lower_hex`.
2. Define `pub type ProjectMemoryManifest = BTreeMap<String, String>;` mapping relative virtual path to lowercase 64-hex SHA-256 digest. Add `pub fn validate_manifest(manifest: &ProjectMemoryManifest) -> Result<()>` verifying every key passes `validate_virtual_path` and every value is 64 lowercase ASCII hex characters (fail closed on malformed paths or digests). Add `pub fn validate_file_digest(digest: &str) -> Result<()>` reused by both manifest and blob validation.
3. Add `ProjectMemorySnapshot::manifest(&self) -> ProjectMemoryManifest` and `ProjectMemorySnapshot::content_blobs(&self) -> BTreeMap<String, String>` (or a helper returning `HashMap<String, String>` / `BTreeMap<String, String>` mapping digest to content).
4. Add `pub fn missing_turn_merge_digests(base: &ProjectMemoryManifest, canonical: &ProjectMemoryManifest, replica: &ProjectMemoryManifest, available_digests: &BTreeSet<String>) -> Vec<String>` (using `HashSet<&str>` or generic lookup — keep signature clean and deterministic, returning sorted deduplicated digests). For every path `p` across `base`, `canonical`, and `replica`, let `(b, c, r) = (base.get(p), canonical.get(p), replica.get(p))`:
   - If `c == r` or `b == r`, require no worker blobs (three-way merge picks `canonical[p]`, which the daemon already holds).
   - Else if `b == c`, require `r` (if `Some(d)` and not in `available_digests`).
   - Else match `(b, c, r)`:
     - `(None, Some(_), Some(rd))` -> require `rd` if absent.
     - `(Some(_), None, Some(rd))` -> require `rd` if absent.
     - `(Some(_), Some(_), None)` -> require no worker blobs (edit-over-delete keeps `canonical[p]`).
     - `(Some(bd), Some(_), Some(rd))` -> require `bd` and `rd` if absent.
     - Any other combination is unreachable because `b == c`, `b == r`, or `c == r` already matched.
5. Add `pub fn merge_trees_with_manifests(base: &ProjectMemoryManifest, canonical: &ProjectMemorySnapshot, canonical_manifest: &ProjectMemoryManifest, replica: &ProjectMemoryManifest, blobs: &HashMap<String, String>) -> Result<TreeMerge>`. Run the exact same decision logic as `merge_trees` (`:85-153`), resolving `base` and `replica` texts from `canonical` (via digest index) or `blobs` ONLY for the cases above, failing with an error if a required digest is missing, filtering `merged` through `is_memory_document`, and calling a shared `resolve_path_collisions_with_replica_keys(&mut tree, |path| replica.contains_key(path))` reused by `merge_trees` so there is strictly ONE collision-resolution implementation!
6. Add a small helper `pub fn reconstruct_snapshot(manifest: &ProjectMemoryManifest, lookup: impl Fn(&str) -> Option<&str>) -> Result<ProjectMemorySnapshot>` that calls `validate_manifest(manifest)` and constructs `ProjectMemorySnapshot`, failing closed if any digest is missing. Add `pub fn verify_blob_batch(blobs: &BTreeMap<String, String>) -> Result<()>` that checks `file_content_digest(content) == *digest` for every entry.

In `mj-core/src/relay.rs`:

1. Add `pub const RELAY_PROJECT_MEMORY_DELTA_PROTOCOL: u32 = 110;` with a concise doc comment explaining manifest-and-blob delta project-memory turn sync (checking fresh `origin/master` first so `110` is strictly `previous + 1` if upstream moved!).
2. Update `pub const RELAY_PROTOCOL_VERSION: u32 = RELAY_PROJECT_MEMORY_DELTA_PROTOCOL;` and re-export the new protocol structs from `mj-core/src/relay.rs` alongside `ProjectMemoryTurnSnapshot`.

In `mj-core/src/relay/protocol.rs`:

1. Add tiny shared raw-gzip-JSON helpers `encode_gzip_json<T: Serialize>(value: &T) -> Result<Vec<u8>>` and `decode_gzip_json<T: DeserializeOwned>(bytes: &[u8]) -> Result<T>` using `flate2::write::GzEncoder` (`Compression::fast()` or `default()` — use `Compression::fast()` for lower CPU on fast LAN and still strong compression on Markdown text, or `default()` matching `ProjectMemoryWireTree`; pick `Compression::fast()` consistently for raw gzip JSON) and `flate2::read::GzDecoder`. (Note: like `ProjectMemoryWireTree`, compression and decompression run on `spawn_blocking` and have no speculative size cap because both endpoints are trusted `mj` processes.)
2. Define three `#[serde(deny_unknown_fields)]` structs:
   - `ProjectMemoryTurnManifest { pub id: String, pub base: ProjectMemoryManifest, pub tree: Option<ProjectMemoryManifest> }` where `tree: None` encodes `tree == base` (pure pull), halving manifest bytes when the worker made no local edits.
   - `ProjectMemoryBlobBatch { pub blobs: BTreeMap<String, String> }` mapping 64-hex SHA-256 digest to UTF-8 text.
   - `ProjectMemoryDeliverDelta { pub manifest: ProjectMemoryManifest, pub blobs: BTreeMap<String, String> }` containing the complete merged manifest (absent paths encode deletions) plus only the distinct blobs absent from the worker's frozen `{base U tree}` union.
3. Add two variants to `ProjectMemoryTransferAction`:
   - `BeginTurnManifest { absorbed: Option<String>, head_version: TreeVersion }`
   - `ReadTurnBlobs { id: String, digests: Vec<String> }`
4. Add one variant to `ProjectMemoryUploadKind`:
   - `DeliverDelta { id: String, version: TreeVersion }`
5. In `RelayRequest::minimum_protocol` (`mj-core/src/relay/protocol.rs:1021-1029`), insert a match arm **before** the existing `BeginTurnSnapshot | Deliver` (99) arm and wildcard (59) arm mapping `BeginTurnManifest`, `ReadTurnBlobs`, and `BeginUpload { kind: DeliverDelta { .. }, .. }` to `super::RELAY_PROJECT_MEMORY_DELTA_PROTOCOL`.
6. Add `pub fn project_memory_read_blobs_max_digests(protocol_version: u32, request_id: &str, handout_id: &str) -> Result<usize>` computed from the exact relay frame limit (`MAX_RELAY_FRAME_BYTES` or equivalent constant used by `relay_transfer_chunk_capacity` at line 382) minus the serialized empty-`digests` `RelayRequestEnvelope` template (including newline), divided by `67` (`"64-hex",`), returning `ensure!(max >= 1, ...)`.

### Milestone 2b: Worker-side delta handlers in `mj-worker/src/worker_runtime/unix/requests.rs`

1. Add a private struct `FrozenTurnMemory`:
   - `id: String`
   - `replica: ProjectMemoryReplicaIdentity`
   - `blobs: HashMap<String, String>` (deduplicated union of all `(file_content_digest(content), content)` from `base` and `tree`).
2. Add `frozen_turn: Option<FrozenTurnMemory>` to `ConnectionProjectMemoryTransfer` (`:884`). Keep `#[derive(Default)]`. Because `ConnectionProjectMemoryTransfer` lives on the per-connection state, dropping the connection frees `frozen_turn` automatically.
3. Clear `transfer.frozen_turn = None;` at the start of `BeginTurnSnapshot` and `BeginSnapshot` (and on `BeginTurnManifest` once tool/transfer checks pass, before setting the new `frozen_turn` or when returning `InSync`), and also when an upload detects `replica` changed, so a connection can never hold stale frozen blobs across snapshots or reloads. Do **not** clear `frozen_turn` when `ReadSnapshotPage` completes (`page.complete`) — that is specifically what allows subsequent `ReadTurnBlobs` calls and `DeliverDelta` reconstruction to read from the same frozen snapshot! On `Abort`, clear `transfer.active = ActiveProjectMemoryTransfer::None` (keep or clear `frozen_turn`? Wait: if a client aborts a `ReadTurnBlobs` or `DeliverDelta` mid-transfer, the client exits that sync round and starts a fresh `BeginTurnManifest` on retry, so clearing `transfer.frozen_turn = None` inside `Abort` guarantees no leaked memory after aborted transfers!).
4. Handle `Action::BeginTurnManifest { absorbed, head_version }`:
   - Reject if `transfer.active` is not `None` (same `ensure!` as `BeginTurnSnapshot`).
   - If `!tools.is_empty()`, return `ResultKind::Busy` (without mutating `frozen_turn`).
   - Clear `transfer.frozen_turn = None`.
   - Call unchanged `crate::worker_runtime::project_memory::snapshot(memory, absorbed.as_deref(), head_version)?`; if `None`, return `ResultKind::InSync`.
   - Compute `base_manifest = base.manifest()`. If `tree == base`, set `tree_manifest = None`; else compute `tree_manifest = Some(tree.manifest())`.
   - Populate `blobs: HashMap<String, String>` from `base.files` and (if dirty) `tree.files`, keyed by `file_content_digest(&content)`.
   - Encode `ProjectMemoryTurnManifest { id: id.clone(), base: base_manifest, tree: tree_manifest }` with `encode_gzip_json` into raw `Vec<u8>`.
   - Store `transfer.frozen_turn = Some(FrozenTurnMemory { id, replica: ProjectMemoryReplicaIdentity::from_config(memory), blobs })`.
   - Allocate `transfer_id`, set `transfer.active = ActiveProjectMemoryTransfer::Download { transfer_id, download: FrozenSnapshotDownload::new(bytes) }`, and return `ResultKind::SnapshotStarted { transfer_id, total_bytes }`.
5. Handle `Action::ReadTurnBlobs { id, digests }`:
   - Reject if `transfer.active` is not `None`.
   - Look up `frozen = transfer.frozen_turn.as_ref()` (error if `None`).
   - If `frozen.replica != ProjectMemoryReplicaIdentity::from_config(memory)`, clear `transfer.frozen_turn = None` and bail `"project-memory replica changed after snapshot started; restart the transfer"`.
   - `ensure!(frozen.id == *id, "project-memory handout ID does not match this connection's frozen snapshot")`.
   - Build `blobs: BTreeMap<String, String>` by validating each requested digest (`validate_file_digest`) and copying from `frozen.blobs.get(digest)` (bailing if any digest is missing from the frozen snapshot; deduplicating repeated digests automatically via `BTreeMap`).
   - Encode `ProjectMemoryBlobBatch { blobs }` via `encode_gzip_json`, allocate `transfer_id`, store `ActiveProjectMemoryTransfer::Download`, and return `ResultKind::SnapshotStarted { transfer_id, total_bytes }`.
6. Handle `UploadKind::DeliverDelta { id, version }` inside `Action::CommitUpload`:
   - IMPORTANT: before line 1175 parses `bytes` as `ProjectMemoryWireTree`, match on `kind` first so `UploadKind::DeliverDelta` decodes `bytes` via `decode_gzip_json::<ProjectMemoryDeliverDelta>(&bytes)` while `Deliver`, `InstallSnapshot`, and `ReplaceTree` continue decoding `ProjectMemoryWireTree` identically!
   - Also inside `BeginUpload`, when `matches!(kind, UploadKind::DeliverDelta { .. })`, validate right away that `frozen_turn` exists, matches `id`, and matches `ProjectMemoryReplicaIdentity::from_config(memory)` (failing fast before sending pages if the replica already swapped or snapshot wasn't begun!).
   - Inside `CommitUpload` for `DeliverDelta { id, version }`: take `frozen = transfer.frozen_turn.take()` (bailing if `None`, mismatched `id`, or mismatched `replica` — note restore? No, `std::mem::take` already discards failed transfer state cleanly and retry starts fresh `BeginTurnManifest`). Call `verify_blob_batch(&delta.blobs)?`. Call `reconstruct_snapshot(&delta.manifest, |digest| frozen.blobs.get(digest).or_else(|| delta.blobs.get(digest)).map(String::as_str))?`. Verify `reconstructed.version() == version` (bail with clear context if mismatched!). Call unchanged `crate::worker_runtime::project_memory::deliver(memory, &id, reconstructed, version, tools)?` and return `ResultKind::Delivered { outcome }`.
   - Verify no Unix-only imports or APIs are added so Windows compilation stays clean.

### Milestone 2c: Client and daemon integration in `mj-session-runtime`

In `mj-session-runtime/src/worker_client/relay.rs` (and re-exports in `mj-session-runtime/src/worker_client.rs` if needed):

1. Factor the raw-byte paged upload loop out of `upload_project_memory` into a private helper `upload_project_memory_bytes(&mut self, kind: ProjectMemoryUploadKind, bytes: Vec<u8>, cancel: Option<&CancellationToken>) -> Result<MemoryResult>` so both full-tree uploads and `DeliverDelta` share ONE identical chunking, cancellation, logging, and abort implementation!
2. Add `pub fn supports_project_memory_delta(&self) -> bool { self.protocol_version >= mj_core::relay::RELAY_PROJECT_MEMORY_DELTA_PROTOCOL }`.
3. Add `pub enum ProjectMemoryTurnManifestResult { Busy, InSync, Manifest(mj_core::relay::ProjectMemoryTurnManifest) }`.
4. Add `pub async fn project_memory_turn_manifest(&mut self, absorbed: Option<String>, head_version: TreeVersion, cancel: &CancellationToken) -> Result<ProjectMemoryTurnManifestResult>` calling `BeginTurnManifest`, downloading via existing `download_memory_pages`, and decoding `ProjectMemoryTurnManifest` on `spawn_blocking` via `decode_gzip_json` (plus validating both `base` and optional `tree` manifests via `validate_manifest`!).
5. Add `pub async fn read_project_memory_turn_blobs(&mut self, id: &str, digests: &[String], cancel: &CancellationToken) -> Result<BTreeMap<String, String>>`:
   - If `digests.is_empty()`, return `Ok(BTreeMap::new())` with zero RPCs.
   - Split `digests` into chunks of `project_memory_read_blobs_max_digests(self.protocol_version, &self.request_id_for(u64::MAX), id)?`.
   - For each chunk, send `ReadTurnBlobs { id: id.to_owned(), digests: chunk.to_vec() }`, download via `download_memory_pages`, decode on `spawn_blocking` via `decode_gzip_json::<ProjectMemoryBlobBatch>`, call `verify_blob_batch`, verify every requested digest in `chunk` was returned (fail closed if worker omitted one!), and insert into the combined `BTreeMap`.
6. Add `pub async fn deliver_project_memory_delta(&mut self, id: String, delta: ProjectMemoryDeliverDelta, version: TreeVersion, cancel: &CancellationToken) -> Result<ProjectMemoryDeliveryOutcome>` encoding `delta` on `spawn_blocking` with `encode_gzip_json` and uploading via `upload_project_memory_bytes(UploadKind::DeliverDelta { id, version }, bytes, Some(cancel))`.
7. In `fence_project_memory_snapshot` (`:715-730`): if `self.supports_project_memory_delta()`, send `BeginTurnManifest` instead of `BeginTurnSnapshot` so checkpoint fencing does not compress and serialize two full trees only to discard them (Wait: verify all existing fence callers close/replace the connection or abort cleanly; check `fence_project_memory_snapshot` callers and keep identical behavior!).

In `mj-session-runtime/src/project_memory_merge.rs`:

1. Add `ConflictResolutionSession::merge_turn_manifest` calling `mj_core::project_memory::merge_trees_with_manifests` and feeding the resulting `TreeMerge` into the exact same conflict-resolution body (factor lines 189+ of `resolve_merge` into `resolve_tree_merge(merged: TreeMerge, ...)` so there is ONE single conflict-resolution implementation!).
2. Add `pub(crate) fn replica_change_notice_from_manifests(tree: ProjectMemorySnapshot, merged_manifest: &ProjectMemoryManifest, resolutions: Vec<ConflictResolutionRecord>, replica_manifest: &ProjectMemoryManifest) -> Option<ReplicaChangeNotice>` sharing the formatting tail of `replica_change_notice` (`:487+`) so pure pulls never need old `base` text to emit exact `added`/`updated`/`removed` notices!

In `mj-session-runtime/src/session_manager/standalone.rs`:

1. Keep `sync_turn_project_memory` (`:1680-1786`) running the existing `BeginTurnSnapshot` + `deliver_project_memory` flow unchanged whenever `!client.supports_project_memory_delta()`.
2. When `client.supports_project_memory_delta()`, run `sync_turn_project_memory_delta`:
   - In `'snapshot: loop`: read canonical state, call `client.project_memory_turn_manifest(absorbed, canonical.version, &cancel)`. Return `Ok(false)` on `Busy`, `Ok(true)` on `InSync`.
   - Let `base_manifest = manifest.base`, `replica_manifest = manifest.tree.as_ref().unwrap_or(&base_manifest)`, `handout_id = manifest.id`.
   - Compute `worker_known_digests: HashSet<String>` = union of values in `base_manifest` and `replica_manifest`.
   - Create `fetched_blobs: HashMap<String, String>` (retained across CAS retries inside the inner loop!).
   - In the inner CAS loop:
     - Compute `canonical_manifest = canonical.tree.manifest()` (on `spawn_blocking` if tree is non-trivial, or in one closure with missing-digest calculation so we don't block the async runtime!).
     - Collect `available_digests`: all digests in `canonical_manifest` plus keys of `fetched_blobs`.
     - Compute `missing = missing_turn_merge_digests(&base_manifest, &canonical_manifest, replica_manifest, &available_digests)`.
     - If `!missing.is_empty()` (note: always empty on pure pull `manifest.tree.is_none()`!): call `client.read_project_memory_turn_blobs(&handout_id, &missing, &cancel)` and merge into `fetched_blobs`.
     - Call `resolutions.merge_turn_manifest(&base_manifest, &canonical.tree, &canonical_manifest, replica_manifest, &fetched_blobs, &resolver, &cancel).await?` (note: check cancellation identically to the protocol-99 path).
     - Commit via unchanged `commit_canonical(&root, &expected, &session, &tree, Some(&handout))`. On `SwapOutcome::Changed`, reload canonical; if `canonical.absorbed.get(session_id) != previous_absorbed`, `continue 'snapshot`, else `continue` (reusing `fetched_blobs` and requesting any newly missing digests against the updated canonical tree!).
     - Compute `merged_manifest = merged.manifest()` and build `ProjectMemoryDeliverDelta { manifest: merged_manifest.clone(), blobs }` containing ONLY distinct `(digest, content)` pairs in `merged` where `!worker_known_digests.contains(&digest)` (encoding on `spawn_blocking`).
     - Call `client.deliver_project_memory_delta(handout_id, delta, version, &cancel).await?`.
     - Handle `Dirty if !dirty_round => { dirty_round = true; continue 'snapshot; }`, `Delivered => enqueue replica_change_notice_from_manifests(...) + return Ok(true)`, and other outcomes `return Ok(true)` identically to protocol 99!
   - Preserve exact tracing fields (`direction = "download" | "upload"`, `bytes`, `pages`, `elapsed_ms`, `"project-memory transfer finished"`) so operators can directly compare bytes before and after deployment!

### Milestone 2d: Tests and validation

Add focused tricky-condition and integration tests (zero trivial happy-path unit tests, following `AGENTS.md:485-516`, using `>64 KiB` payloads where testing streaming/paging):

1. `mj-core/src/project_memory.rs`: property/matrix test verifying `missing_turn_merge_digests` + `merge_trees_with_manifests` returns the exact same `TreeMerge` (`tree` and `conflicts`) as `merge_trees` across pure pull, single-file dirty edit with concurrent unrelated canonical edits/deletions, three-way line merge conflict, add/add conflict, edit-over-delete (both directions), whitespace-only document filtering (`is_memory_document`), and file-vs-descendant path collisions (`resolve_path_collisions`), while proving zero stale `base` blobs are requested for untouched paths or deletions. Also verify `validate_manifest` rejects traversal paths and non-64-hex digests, and `verify_blob_batch` rejects tampered content.
2. `mj-worker/src/worker_runtime/relay_tests.rs`:
   - Protocol gating test: protocol `109` (`RELAY_PROJECT_MEMORY_DELTA_PROTOCOL - 1`) rejects `BeginTurnManifest`, `ReadTurnBlobs`, and `DeliverDelta` while continuing to serve `BeginTurnSnapshot` and `Deliver` cleanly.
   - Worker delta lifecycle test (`>64 KiB` multi-page): `BeginTurnManifest` retains `frozen_turn` across `ReadSnapshotPage` completion; `ReadTurnBlobs` serves only frozen blobs and rejects unknown digests or mismatched handout IDs; `DeliverDelta` rejects tampered blob digest, missing digest, mismatched `TreeVersion`, and post-reload replica identity swap without mutating the replica; valid `DeliverDelta` reconstructs from `frozen_turn U delta.blobs`, clears `frozen_turn`, applies deletions and updates via `deliver()`, and `Abort` clears `frozen_turn`.
   - Verify `Busy` when `ToolsInFlight` is non-empty does not clobber connection state, and `InSync` clears `frozen_turn` and transfers zero manifests/blobs.
3. `mj-session-runtime/src/worker_client/tests.rs` and/or `mj-session-runtime/src/session_manager/tests.rs`:
   - End-to-end `sync_turn_project_memory` test over a real protocol-110 worker relay covering: (a) pure pull with a `>100 KiB` tree where 1 file changed and 1 file deleted on canonical — verify `0` blob fetches from worker and uploaded `DeliverDelta` bytes are tiny relative to full tree, plus accurate `ReplicaChangeNotice` (`added`/`updated`/`removed`); (b) dirty push where worker edits 1 file while canonical concurrently modified 5 unrelated `>32 KiB` files — verify worker uploads ONLY its edited file (not the 5 stale `base` files!) and downloads ONLY the 5 canonical files; (c) CAS retry (`SwapOutcome::Changed`) where canonical modifies the *same* file mid-sync, forcing a follow-up `ReadTurnBlobs` for `base[p]` while reusing already-fetched blobs, producing an exact three-way merge; (d) `Dirty` delivery during transfer triggering the single follow-up `'snapshot` round; (e) interrupted delivery after canonical commit promoting `absorbed` handout cleanly on reconnect; (f) protocol-109 (`< 110`) worker seamlessly falling back to the legacy `BeginTurnSnapshot` / `Deliver` path; (g) `fence_project_memory_snapshot` on protocol 110.
   - Also check `project_memory_read_blobs_max_digests` chunking splits digest lists when a slice exceeds a single relay frame boundary (or test with real chunk boundary).

### Milestone 3: Review, push, deferred issue, and install

1. Update this ExecPlan's `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective`.
2. Commit directly on `master` (staging only modified/created files, never `git add -A`).
3. Call `mcp_mj-review_request_review` and resolve every legitimate finding cleanly (never bypassing push hooks).
4. If upstream moved, run `git fetch origin master && git merge origin/master` (never rebase), re-run affected tests only if upstream changed overlapping paths, and `git push origin master`.
5. File a `BrokkAi/mjolnir` issue for skipping redundant `install_memory_seed` uploads on `Unpark` (`RefreshProfileOnly`) when the selected target replica identity is verified intact.
6. Run `scripts/install.sh` (from this checkout once clean and committed, never modifying source files while it builds) and report before/after installed version + any daemon handoff note.

## Concrete Steps

All commands run with working directory `/home/jonathan/Projects/mjolnir/.mj/clones/5992a2122571ac7c7e303ec069a19314` (outside the sandbox when network, `.git` locks, or build storage requires it; check `mbx` before running Cargo commands).

    cargo test -p brokk-mj-worker-staging --lib project_memory
    cargo test -p brokk-mj-core --lib project_memory
    cargo test -p brokk-mj-core --lib relay
    cargo test -p brokk-mj-worker --lib project_memory
    cargo test -p brokk-mj-worker --lib turn_memory
    cargo test -p brokk-mj-session-runtime --lib project_memory
    cargo test -p brokk-mj-session-runtime --lib turn_memory
    cargo clippy -p brokk-mj-core -p brokk-mj-worker-staging -p brokk-mj-worker -p brokk-mj-session-runtime --all-targets -- -D warnings
    cargo fmt --check

Verify every filter reports a non-zero test count (Cargo prints `test result: ok. N passed; 0 failed` where `N > 0`). Check exact crate package names in each crate's `Cargo.toml` if a `-p` prefix differs (for example `brokk-mj-core` vs `mj-core`).

After pushing to `origin/master`, run:

    ./scripts/install.sh

Do not edit, commit, merge, or check out files in the clone while `scripts/install.sh` is running.

## Validation and Acceptance

Acceptance requires all of the following observed behaviors:

1. `install_memory_seed` completes past a tight operation deadline without cancelling the parent executor (`512 KiB` fixture) and passes a real `>64 KiB` compressed-SSH roundtrip and truncated-gzip fail-closed test in `mj-worker-staging`.
2. Protocol-110 `sync_turn_project_memory` transfers zero worker file blobs on pure pull, transfers only edited/conflicting blobs on dirty push even when unrelated canonical files changed, fetches newly required `base` blobs across CAS retries while reusing already-fetched blobs, delivers only absent merged blobs, verifies `TreeVersion` before calling `deliver()`, preserves `Busy`/`InSync`/`Dirty`/absorption/reload-identity semantics, and emits exact `ReplicaChangeNotice` file lists.
3. Protocol-109 (and older) workers reject protocol-110 actions cleanly and remain fully interoperable via the existing `BeginTurnSnapshot` + `Deliver` path.
4. All targeted test filters pass with non-zero counts, `cargo clippy --all-targets -- -D warnings` is clean on all touched crates, `cargo fmt --check` passes, `mj-review` passes, commits are pushed to `origin/master`, and `scripts/install.sh` completes cleanly.

## Idempotence and Recovery

All edits are additive on `master` with protocol-version gating (`110` vs `< 110`). If a worker disconnects mid-delta-sync, both sides drop the volatile connection transfer (`frozen_turn` and `active` on the worker; `fetched_blobs` on the daemon), leaving the worker's durable `Record` and the daemon's `CanonicalMemory` unchanged (or holding the committed `absorbed` handout ID so the next `BeginTurnManifest` promotes it without replaying edits). Existing running workers compiled at protocol `<= 109` stay unaffected across daemon restart until replaced while idle.

## Artifacts and Notes

Prior investigation artifacts stored in this checkout's agent report directories (untracked, not committed):

    .mj/agents/c6c289fb76663b9108bf0a0d62bebcaa/memory-seed-report.md
    .mj/agents/551514eac84e8a62d4412904b01473aa/rsync-eval.md
    .mj/agents/551514eac84e8a62d4412904b01473aa/delta-recon.md

Related GitHub issue filed from Milestone 1a review: `BrokkAi/mjolnir#1840` (shared `Unpark` post-`StdinFinished` stall guard).

## Interfaces and Dependencies

Reuses existing workspace dependencies only (`sha2`, `flate2`, `base64`, `serde`, `serde_json`, `anyhow`, `tokio`, `tokio_util`) — adds zero new crates to `Cargo.toml` or `Cargo.lock`.

In `mj-core/src/project_memory.rs`:

    pub type ProjectMemoryManifest = BTreeMap<String, String>;
    pub fn file_content_digest(content: &str) -> String;
    pub fn validate_file_digest(digest: &str) -> Result<()>;
    pub fn validate_manifest(manifest: &ProjectMemoryManifest) -> Result<()>;
    pub fn verify_blob_batch(blobs: &BTreeMap<String, String>) -> Result<()>;
    pub fn reconstruct_snapshot<'a>(
        manifest: &ProjectMemoryManifest,
        lookup: impl Fn(&str) -> Option<&'a str>,
    ) -> Result<ProjectMemorySnapshot>;
    pub fn missing_turn_merge_digests(
        base: &ProjectMemoryManifest,
        canonical: &ProjectMemoryManifest,
        replica: &ProjectMemoryManifest,
        available_digests: &HashSet<String>,
    ) -> Vec<String>;
    pub fn merge_trees_with_manifests(
        base: &ProjectMemoryManifest,
        canonical: &ProjectMemorySnapshot,
        canonical_manifest: &ProjectMemoryManifest,
        replica: &ProjectMemoryManifest,
        blobs: &HashMap<String, String>,
    ) -> Result<TreeMerge>;

In `mj-core/src/relay.rs`:

    pub const RELAY_PROJECT_MEMORY_DELTA_PROTOCOL: u32 = 110;
    pub const RELAY_PROTOCOL_VERSION: u32 = RELAY_PROJECT_MEMORY_DELTA_PROTOCOL;

In `mj-core/src/relay/protocol.rs`:

    pub struct ProjectMemoryTurnManifest {
        pub id: String,
        pub base: ProjectMemoryManifest,
        pub tree: Option<ProjectMemoryManifest>,
    }
    pub struct ProjectMemoryBlobBatch {
        pub blobs: BTreeMap<String, String>,
    }
    pub struct ProjectMemoryDeliverDelta {
        pub manifest: ProjectMemoryManifest,
        pub blobs: BTreeMap<String, String>,
    }
    pub enum ProjectMemoryTransferAction {
        // ...existing variants unchanged...
        BeginTurnManifest {
            absorbed: Option<String>,
            head_version: TreeVersion,
        },
        ReadTurnBlobs {
            id: String,
            digests: Vec<String>,
        },
    }
    pub enum ProjectMemoryUploadKind {
        // ...existing variants unchanged...
        DeliverDelta {
            id: String,
            version: TreeVersion,
        },
    }
    pub fn project_memory_read_blobs_max_digests(
        protocol_version: u32,
        request_id: &str,
        handout_id: &str,
    ) -> Result<usize>;
    pub fn encode_gzip_json<T: Serialize>(value: &T) -> Result<Vec<u8>>;
    pub fn decode_gzip_json<T: DeserializeOwned>(bytes: &[u8]) -> Result<T>;

In `mj-session-runtime/src/worker_client/relay.rs`:

    pub enum ProjectMemoryTurnManifestResult {
        Busy,
        InSync,
        Manifest(mj_core::relay::ProjectMemoryTurnManifest),
    }
    impl RelayClient {
        pub fn supports_project_memory_delta(&self) -> bool;
        pub async fn project_memory_turn_manifest(
            &mut self,
            absorbed: Option<String>,
            head_version: mj_core::project_memory::TreeVersion,
            cancel: &tokio_util::sync::CancellationToken,
        ) -> Result<ProjectMemoryTurnManifestResult>;
        pub async fn read_project_memory_turn_blobs(
            &mut self,
            id: &str,
            digests: &[String],
            cancel: &tokio_util::sync::CancellationToken,
        ) -> Result<BTreeMap<String, String>>;
        pub async fn deliver_project_memory_delta(
            &mut self,
            id: String,
            delta: mj_core::relay::ProjectMemoryDeliverDelta,
            version: mj_core::project_memory::TreeVersion,
            cancel: &tokio_util::sync::CancellationToken,
        ) -> Result<mj_core::relay::ProjectMemoryDeliveryOutcome>;
    }
