# Live, delta-synced checkpoints: one mechanism, no quiescing, restore as crash recovery

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Mjolnir (the `mj` command) runs coding agents in sessions. Each session runs on a target: the local machine, a Podman container, or a remote host reached over SSH (including EC2 hosts that `mj ec2` creates, where sessions run in Podman containers). The daemon (`mj daemon-run`, the control plane that owns the database) keeps each session's record and its transcript, which it builds from the event stream the worker sends. The worker (`mj-worker`, one process per session, on the target) runs the agent's harness (Claude Code, Codex, and others) and owns the session's Git checkout.

Today a session's work is saved only when it is suspended. Suspend stops the agent's processes, freezes the worker so that its state and the daemon's transcript match exactly, packs a full checkpoint archive (Git delta, full transcript, the harness's native session files, worker state), and downloads all of it. That is expensive and pauses the agent, so it happens once. If a target is lost while a session runs, everything since the last suspend is gone.

The end goal, stated by the user, is to run sessions safely on EC2 spot instances, which AWS can reclaim with about two minutes' warning.

After this change, the daemon keeps a session mirror: an up-to-date copy of everything needed to restart each running session elsewhere. It refreshes the mirror without pausing the agent, at the end of every turn, after every commit (commits usually happen mid-turn), on a spot interruption notice, and at suspend. A sync sends only what changed: the new part of the harness's native session files, five small fields of worker state, and the Git delta when Git changed. Our own transcript is never re-sent, because the daemon already has it. A checkpoint is a published generation of the mirror. Restoring one (Resume on another target, Move, or recovery after a target is lost) rebuilds the session on the destination through the same restore-seed path today's Resume uses, and the worker comes up as it would after an unclean shutdown. On EC2, the session's keep directory (`.mj/keep`, exported as `MJ_KEEP_DIR`) goes from the instance straight to S3, through URLs the daemon presigns, so a replacement instance can pull it. Suspend becomes "stop processes, final sync, tear down". There is one checkpoint mechanism.

The premise, ruled by the user: agents and harnesses demonstrably recover from an unclean machine shutdown, so they can tolerate a checkpoint copied while they kept running.

To see it working, in an isolated test instance named `live-ckpt`:

1. Start a session on a Podman container target in a managed clone of a repository with a reachable origin.
2. In one turn, ask the agent to edit a file and commit it, then edit another file without committing.
3. Watch the daemon log record a sync after the commit and another at turn end. Each reports kilobytes transferred, not the transcript's size.
4. Remove the container and its volumes out of band, so that the target is confirmed absent.
5. Run `mj --instance live-ckpt resume --session <id> --target local`. The agent continues the same native conversation. `git log` shows the commit, and `git diff` shows the uncommitted edit.
6. Suspend a second session. It takes seconds, and its final sync is small.
7. On an EC2 spot test instance, simulate an interruption notice. The final sync and the keep push happen. Once AWS reports the instance terminated, Resume restores the session and its keep directory on a new instance.


## Progress

- [x] (2026-12-03) User direction: one common checkpoint mechanism, captured without quiescing, transferring deltas instead of full transcripts. The earlier commit-snapshot design is shelved on local branch `commit-snapshots` (22 commits).
- [x] (2026-12-03) Reconnaissance: quiescence dependencies, checkpoint bytes and transfer options, crash recovery as the restore model, relay state versus the event stream, per-harness native write patterns (from source; not conclusive). Reports are under `.mj/agents/` (untracked).
- [x] (2026-12-03) User rulings: sync at turn end, at mid-turn commits and at suspend; keep directory to S3 for EC2 with a zero-config default; AWS-reported termination counts as target loss (classification only); daemon-presigned URLs instead of an instance role; rsync only if measurement requires it, and if so delivered through an mj-owned mise layer.
- [x] (2026-12-03) Advisor review of the first draft. It replaced the mirrored-journal restore with seed restore and corrected ownership, Git, migration and rsync details (Decision Log).
- [x] (2026-12-03) Prototype A (seed restore from a Running projection plus stale worker fields): works end to end through attach at F, with three gaps that need restore-time steps. Commit fcc467d9d in worktree `.worktrees/proto-journal`; test `live_ckpt_seed` (1 passed).
- [x] (2026-12-03) Transfer settled: mj's own sync engine with four sync types (AppendLog, CompressedAppendLog, WholeFile, SqlitePages), no rsync.
- [x] (2026-12-03) Prototype B: Codex 0.170.0, Claude 2.1.326, DSH 0.2.2-rc.5, OpenCode 2.2.7, Antigravity 1.5.16 and Muse 1.4.25 all recall an established fact after a live copy and a fresh worker. Kimi (quota), Grok (no login) and mcode (not yet on master) are untested. Driver `tests/e2e/live_checkpoint_native_copy.py` and helper `mj-checkpoint/examples/live_native_copy.rs` kept on master (7f400f3a9, c87ca2bed); Prototype A's `live_ckpt_seed` test kept (5212ae00b).
- [x] (2026-12-03) Milestone 1: live Git capture, `capture_live_workspace_snapshot(runner, checkout, pack_path, origin_override)` in `mj-checkpoint/src/snapshot.rs`; 4 `live_capture` and 55 `snapshot::` tests pass. An in-progress operation records HEAD and refs only (no tracked edits), with a notice; external worktrees and submodule commits are reported as omitted.
- [x] (2026-12-03) Milestone 2 on master (store slice 8ebb15cc0 through f41fb35dc).
  - **Pieces:** store revision 172 (compatible); the worker sync engine for four sync types, with tail-window identity and file-backed SQLite staging; the materializer (`live/` appends, chunk hashes, SQLite base plus page patches); the shared mirror format and synchronous reader in `mj-checkpoint`; worker handlers on the bulk connection; the session-actor sync owner with coalescing; one sync-slot exclusion taken by restore and both destroy paths; owner-only mirror permissions.
  - **Tests:** checkpoint 5, controller 1, core 1, daemon 2, server 1, session-runtime 10, worker 3, store 3, web unit 7, deterministic Playwright 29; clippy over all eight packages and `cargo fmt --check` pass.
  - **Not yet done:** the 400 MiB measurement of wire bytes, daemon bytes written and wall time.
  - **Follow-up, pre-existing:** stopped destroy runs synchronous controller work on an async worker thread.
- [x] (2026-12-03) Milestone 3 on master (through c4fb06157).
  - **Pieces:** one restore-source selector, used by Resume, cross-target Move, checkout and native-data repair, and preflight; the sync slot held from selection through restore, with a proof token; full restore through a transient archive synthesized from the generation plus a settled canonical session from the store (all in-flight state settled, evidence Unknown when F > S, payloadless wakes dropped); mail re-offer limited to rows accepted after S; repository metadata split between the session record and the worker's `git/checkout.json`; per-attempt spec rewrites keyed by `RestoreSourceId`.
  - **Known limitations:** multi-repository coverage is primary only until Milestone 3.5; raw checkouts on a lost host refuse; borrowed children refuse.
  - **Tests:** controller `mirror_restore` 3 and `resume` 60; `mirror_canonical` 1 in controller and 1 in transcript; checkpoint `mirror_archive` 2; store `mirror_restore` 1; worker `live_sync` 3; clippy on eight packages and fmt pass.
  - **Not yet done:** the full end-to-end restore in an isolated instance.
- [x] (2026-12-03) Measurement and SQLite direct capture: c6cf1a716 (`LIBSQLITE3_FLAGS=-DSQLITE_ENABLE_DBPAGE_VTAB` in `.cargo/config.toml`, with a clear runtime error if an external override drops it; OpenCode keeps the backup-and-scrub path).
- [x] (2026-12-03) Milestone 3.5 on master (107a623f7, 3416f3f35, 03b45398f).
  - **Pieces:** `PrepareSync` carries per-repository inputs from a controller-installed provider shared with suspend's layout; the worker stages `git/<repository-id>/…`; per-repository inheritance and capture ordinals; multi-repository synthesis; cutoff-aware live capture, which fixed the worker passing no origin override.
  - **Tests:** protocol 4; checkpoint live_sync 6 and mirror_archive 3; worker 3; session-runtime 13; controller mirror_restore 3; daemon 2; clippy on six packages and fmt pass.
  - **Not yet done:** a full daemon-driven multi-repository Resume (left to the end-to-end rerun).
- [x] (2026-12-04) End-to-end driver `tests/e2e/live_checkpoint_restore.py` passes real loss (restored onto local), retained volume (same-target recovery) and container-to-local Move. Fixes: per-repository preflight (32c618b12); valid relay IDs for recovery notices (e50d020e7); shared bare-destination settings for Move and Resume with a transcript notice (1b3b2dfcc, 2f965360c); debug-only 8 MiB daemon worker stack for the pre-existing deep debug poll frames (2f965360c).
- [x] (2026-12-04) Merged origin/master (deafadf87). The live-sync relay protocol was renumbered to 104, since upstream shipped 103 for uncertain steering; the `session_mirrors` migration stays 172, after upstream's 171. Everything was revalidated on the merged tree, including all three end-to-end scenarios.
- [x] (2026-12-04) Master CI red after the push of de2b1f5fc; fixed in e0e363e11, merged and pushed as 6bb3f4668 (CI 47277708689 and nightly 47277718132 dispatched). Causes: restart settlement started at ordinal 0 when idle and failed pending tools of completed turns (b9bd2dbf0); the controller tests' stand-in relay opened a second journal owner for `PrepareSync`; a store fixture still expected Lost although a recovery copy now means Error; two Unix-only helpers were dead code on Windows; `.cargo/config.toml` was missing from the daemon-image publish filter. Post-fix validation: projection 73, store ownership 5, controller checkpoint 88, daemon accepted_suspend 20 of 20 repeats, worker relay 471, worker_runtime 477, mailbox_hook 8, release-workflow node tests 23; clippy on worker, controller, store and transcript.
- [x] (2026-12-04) Milestone 4 independent batch on master (793e2b8d4 through adf53d6f8, plus the controller test flake fix e8537602a): SessionWiki discovers stopped sessions from the store; plain directories publish native-only generations; publication returns its generation and time atomically; one shared mirror-to-archive function (`checkpoint/mirror_source.rs`) serves Resume, in-place recovery and Git/bundle export; server availability and retained-container recovery use the restore source; the awaitable final live sync (`final_live_sync`, with its projection rendezvous through S); client and dashboard recovery facts from the daemon verdict. Three review rounds; two P2 findings overridden as follow-ups (below). Validation: about 1,800 tests on the first integrated tree, then the changed suites per round.
- [x] (2026-12-04) Milestone 4 second batch on local master: target-loss classification (removed machines by machine ID and host, AWS `terminated` and account/region-verified NotFound, detached Running Resume admission, evidence-only reclamation, no automatic discard on configuration evidence, explicit destroy classifies), recovery Move replaced by a Resume hint, flake fixes (feed tests, fork-safe fixture executables, controller lock), Windows gating of the measurement helper, and the suspend switchover (floor 173 with `session_mirror_seals` and `session_suspend_generations`, eligible OriginDelta/Cutoff suspends take the final live sync, durable pending/published intent, installed-worker stop, atomic seal with Stopped, legacy sealed-close recovery preserved, rollback honored on recovery). End-to-end: the new `suspend` scenario passes onto Podman and onto local with no archive, a sealed generation, unpushed commit, dirty edit and review ref preserved, recall, and no restore notice; real-loss and move still pass. Combined suites: controller 649, daemon 735, store 396, server 307, core 796, session-runtime 316, TUI golden 36, daemon_startup migrations 4.
- [x] (2026-12-04) One restore-source selector for every consumer: candidates are verified (manifest, published files, seed inputs for full restores; Git parts only for GitOnly), coverage is a preference (newest complete, else newest verifying partial with its missing repositories), deletion decisions need a complete FullRestore copy, each call site declares FullRestore or GitOnly, consumers see only the verified filtered manifest, and the verified selection is carried through preflight and preparation. Commits d331c025e through 845511110.
- [x] (2026-12-04) Merged origin/master (ef2f88f10): upstream took store revisions 176 and 177, so the history-only suspend intent became revision 178 (`HISTORY_ONLY_INTENT_REVISION`, breaking, floor 178). Validation: clippy on store, controller, daemon and CLI; store 401, controller 667 and daemon 751 tests. All failures traced to the upstream test `parked_move_case` rewriting the tracked `script-only-command.sh` dispatcher through its symlink (fixed in 2ad8b0076). Chaos tooling merged (04e76dbc5) after five review rounds; both soak seeds and the four suspend hook cases pass, and the two live-sync hook cases expose the local-path origin defect (Decision Log).
- [x] (2026-12-04) Final switchover (8f3bb1204 through a904d171f): suspend, cross-target Move and Restart all take `take_final_checkpoint`, and the latched capture and its compiler-dead helpers are deleted (79 files, net minus 3,900 lines). Store revision 180 (`LIFECYCLE_MIRROR_INTENT_REVISION`, breaking) follows the mailbox revision 179. Relay protocol 105 carries report directories in PrepareSync. The daemon verdict gains `move_retry`. Validation: controller lifecycle 92, move_session 92, resume 74, restart 24; daemon restart 23, Move 80, close 35; store schema 83; relay protocol 5; session-runtime live_sync 21; TUI golden 36, resume 59, dashboard 27; web unit 7 and deterministic Playwright 30; clippy and fmt. End to end, in isolated instances: move, suspend (onto Podman and local), raw-suspend, real-loss and retained-volume, plus the chaos cases published-intent and cancel-after-publication. There is no end-to-end Restart scenario yet.
- [x] (2026-12-04) Torture on the Mac test host at ad73a3273 (final switchover): two 10-minute seeded `live-checkpoints` soaks (seeds 1001 and 2001, 11 iterations each) and all seven live-checkpoint crash hooks pass with leaks=0, after a lab fix for macOS process identity (bf0b948a4: `ps` reports the daemon as `mj`, not a path). `live_sync_worker_prepared` passes on the Mac, so its Linux timeout looks environmental.
- [ ] Milestone 4 (in progress, started 2026-12-04). Switchover reconnaissance done (`.mj/agents/6d93bf8b5ecf7357bf33d2f313517047/m4-switchover-map.md`). Independent slices running in detached worktrees `.mj/wt-m4-*`: plain-directory generations (`plain`), removed-host and AWS-terminated classification (`loss`), server availability and container upgrade (`readers`), Git and bundle export with the shared mirror-to-archive function (`export`), SessionWiki (`wiki`), awaitable final sync (`final`), client and dashboard recoverability (`client`). Remaining: the suspend and Move switchover, the resume notice with the seal, capture retirement and the floor raise to 173 in one landing.
- [ ] Milestone 5: keep directory to S3 on EC2 through presigned URLs; spot interruption trigger.
- [x] (2026-12-07) Follow-up #1757: verification, clone seeding and restore share one recorded-origin resolver. Absolute file URLs and paths keep `.`/`..` so Git resolves symlinks and `insteadOf` prefixes as capture recorded them; legacy relative origins resolve lexically at the final checkout. Local probes use the clone transport (`git ls-remote`), prerequisite checks batch through one `cat-file --batch-check`, and pre-stop verification runs through `off_async_worker`. Capture canonicalizes `..` only when the spelling crosses the checkout that teardown removes.

- [ ] Milestone 6: end-to-end scenarios.


## Surprises & Discoveries

- Observation: most of what quiescence buys today is teardown (stopping processes, the untracked-file consent, aborting a merge or rebase, sealing the relay) or a guarantee stronger than crash consistency (the relay barrier that freezes dispatch so worker state, daemon projection and native files match exactly). The real hazards for a live capture are Git state read at different moments, worker-owned state that must be read together with its ordinal, SQLite native stores (which need the existing online backup), and native files rewritten in place.
  Evidence: quiescence reconnaissance; `mj-controller/src/controller/lifecycle.rs` around lines 1317 and 1383; `mj-checkpoint/src/checkpoint/capture.rs` around line 926; `mj-checkpoint/src/snapshot.rs` around lines 1154–1207 and 2374–2510; `mj-controller/src/controller/checkpoint/latched.rs` around lines 618–807.

- Observation: restoring a worker from "an older relay snapshot plus a journal tail rebuilt by the daemon" is unsound in ways a round-trip test would not show. Dispatch claims (Pending to InFlight) are committed to the snapshot without a journal event, so an older snapshot plus a tail re-runs an accepted prompt (`mj-worker/src/relay/commands.rs` around lines 2456–2470; `mj-worker/src/relay.rs` around lines 1555–1560). Other snapshot-only state is in the same class: the in-place Move hold, the parked Move context, native-use evidence, ACK and recovery floors. Open also needs records from the retained frontier, not from the snapshot's ordinal, and rejects a snapshot ahead of the journal (`mj-worker/src/relay/journal.rs` around lines 143–190). Digests hash a typed payload, and the journal writer assigns ordinals privately.
  Evidence: advisor review, `/home/jonathan/Projects/mjolnir/.mj/clones/91233b0efdd193066e7b4eeb46c8db10/.mj/agents/` (relay-recovery-findings.md).

- Observation: today's restore never installs a relay snapshot or journal. It refuses a destination that already has relay state and writes a small `RestoredRelaySeed` (frontier and digest, queued prompts, mailbox, a few worker-owned fields). The canonical session it comes from is built entirely from the daemon's projection, except five fields taken from the worker at the cut: assessment_state, notification_stack, mailbox, native_use_evidence and pending_prompt_context.
  Evidence: `mj-checkpoint/src/checkpoint/restore.rs` around lines 213–233; `mj-core/src/relay.rs` around lines 463–508; `mj-transcript/src/projection/materialize.rs` around lines 310–374.

- Observation (Prototype A): a seed built from a Running projection at frontier F, plus the five fields from an earlier ordinal S, starts a real worker, which emits SessionRestarted and attaches at F without conflict. Three gaps remain:
  - `SessionRestarted` settles only when there is no active user turn, so an interrupted user prompt stays Running, with its stream open and its tool Pending (`mj-transcript/src/projection/observation.rs` around lines 891–933).
  - Stale native-use evidence is copied unchanged instead of becoming Unknown.
  - A mailbox message the worker accepted in (S, F] is lost, because accepted outbox rows are never retried (`mj-store` mailbox pending sweep filters `accepted_at IS NULL`).
  Archive validation rejects Running first and streaming items second (`mj-core/src/archive.rs` around lines 983 and 1044). The prototype used the direct seed builder, which bypasses both checks.
  Evidence: `.mj/agents/567dd39ffb489c2b0205e7ec46b54fa3/seed-prototype.md`; commit fcc467d9d.

- Observation: the worker can acknowledge a journaled command before the daemon has the matching event, so a target lost in between loses that event although the client saw success. That is inherent to any asynchronous copy, as it is to a crash.
  Evidence: `mj-worker/src/relay/commands.rs` around lines 1932–1962; `mj-session-runtime/src/session_manager/standalone.rs` around lines 988–1002.

- Observation: checkpoint archives from the last seven days on this host are 22.8 MiB at the median, 39.5 at p90, 74.7 at p99 and 188.7 at most. Individual native files reach 510 MiB (Claude JSONL) and 429 MiB (Codex rollout).
  Evidence: bytes-and-transfer reconnaissance.

- Observation: not every harness is known to only append to its native files:
  - Grok's public source (older than the current 1.0.100 binary) atomically replaces `chat_history.jsonl`.
  - mcode replaces `messages.jsonl` on compaction, rewind and turn settlement, and its strict reads reject a truncated last line.
  - DSH truncates on a failed write or a crash repair.
  - OpenCode, Antigravity, mcode's metadata and Codex's goal store are SQLite.
  - Claude's and Codex's patterns are unverified.
  Pinned and latest versions: Claude 2.1.326 and 2.1.336, Codex 0.170.0 and 0.173.0, Grok 1.0.89 and 1.0.100, Kimi 2.6.3 and 2.9.0, OpenCode 2.2.7 and 2.4.4, DSH bridge 0.8.2, Antigravity 1.5.16 and 1.5.23, Muse 1.4.25-R9361.1.
  Evidence: `.mj/agents/a47b44d81ba72c740cc432508df48de1/native-investigation.md`; mcode notes at `/home/jonathan/Projects/mjolnir/.mj/clones/da74a447b3f711f32a8528539f953714/.mj/agents/5f1e72a225e9b8aa9d7b8352914bb7d7/session-storage.md`.

- Observation (rsync costs, if it were used): on each sync, rsync's delta reads the entire file on both ends, and with `--link-dest` generations the receiver writes a whole new copy of every changed file. With 400–500 MiB logs, that is that much I/O and write on the daemon at every turn end and commit. macOS openrsync (protocol 29) accepts `--link-dest`, `--files-from`, `-0`, `--inplace` and `--stats`, but not `--fsync` or `-s`, and has whole-second mtimes. Native Windows daemons have no system rsync.
  Evidence: advisor review (verified on the Mac test host); `mj-core/src/targets.rs` around lines 40–42.

- Observation: the default session image (`buildpack-deps:noble`) has no rsync; the `mj-dev` and `bifrost-dev` recipes list `apt:rsync`, and their images have `/usr/bin/rsync`.
  Evidence: `podman run` checks on this host; `mise.toml` line 79 in this repository and line 58 in `/home/jonathan/Projects/bifrost`.


- Observation (Prototype B, partial): measurements so far support append-offset.
  - **Codex:** the rollout JSONL grew by appends: 22,712 and 13,556 new bytes per turn, against totals of 209,244 and 222,800. No `.jsonl.zst` rollout appeared.
  - **DSH:** its zstd-compressed session log grew by appends, while its small `sessions/<id>.json` was atomically replaced each turn (75–118 KB). Append-offset sends 77–119 KB per turn against totals of 91–138 KB, mostly that JSON file.
  - **Antigravity:** its two transcript JSONLs grew by appends. Its SQLite writes sit in the WAL, so the online backup is the transferable artifact. It grew 512 KiB to 704 KiB over three turns, sent whole each time.
  - **DSH recovery:** it resumed from a live copy with a fresh worker and recalled the established fact. The existing restart continuation started re-running the interrupted turn, which is expected, not a command replay.
  - **Not yet measured:** Claude (the largest files), Grok, Kimi and mcode. Codex, OpenCode, Antigravity and Muse recovery were inconclusive because of driver defects.
  Evidence: `.mj/agents/694b966e1bdcd30cb5a1d60c9feb3293/findings.md` and its trace directories.

- Observation: DSH's session log is zstd-compressed (`.jsonl.zstd`), so "trim to the last complete line" doesn't apply as written. The equivalent rule for a compressed log is to trim to the last complete frame. DSH resumed from an untrimmed live copy in Prototype B.
  Evidence: as above.

- Observation (Prototype B): Codex recovers from a live copy with a fresh worker. It also recovers from a copy whose last JSONL line is cut off, and from the trimmed copy. Its records end with a newline. Append-offset sends 47,134, 26,125 and 17,744 bytes per turn, against totals of 175,461, 201,586 and 219,330.
  Evidence: `.mj/agents/694b966e1bdcd30cb5a1d60c9feb3293/codex-validation-3/trace.jsonl`.

- Observation: Antigravity's per-conversation SQLite database is the conversation itself: `steps` (13,346 rows of blob payloads in one sample), `gen_metadata`, `executor_metadata` and more. On this host such databases are typically 5–35 MB, with 150 MB, 493 MB and 531 MB at the top (plus a 34 MB WAL on the 493 MB one). OpenCode keeps all sessions of its data directory in one database. Codex's goal store and mcode's metadata are small. Sending the online backup whole per turn is therefore not viable.
  Evidence: `du` and read-only `sqlite3` queries on this host.

- Observation (Prototype B, final):
  - **Recovery:** all six tested harnesses recover from a live copy with a fresh worker.
  - **Truncated last line:** Codex and Claude also recover from a truncated final JSONL record. Muse fails with a truncated last record ("event log storage failed: the retained Workflow authoring binding is unavailable") and recovers once the file is trimmed to the last complete line, so the AppendLog restore trim is required. Every tested JSONL ends complete records with a newline.
  - **Restart continuation:** it can re-run the interrupted work (it repeated a `sleep`). Duplicate side effects were not tested; this is existing crash-recovery behavior.
  - **Per-turn AppendLog bytes against totals:**
    - Claude: 5,337 of 191,637; 19,822 of 211,459; 4,978 of 216,437
    - Codex: 47,134 of 175,461; 26,125 of 201,586; 17,744 of 219,330
    - Muse: 32,721 of 213,373; 75,656 of 289,029; 33,000 of 322,029
  - **SqlitePages:** OpenCode 32–49 KB per turn against 13.56 MB; Antigravity 295–360 KB per turn on a new conversation; 3,080,192 bytes over 3.5 minutes on a live 506 MB database (75 pages changed and 19 appended, of 15,473).
  Evidence: `.mj/agents/694b966e1bdcd30cb5a1d60c9feb3293/findings.md`, `page-deltas.jsonl`, `large-db-delta.json`.

- Observation (end-to-end, first run): for a local Podman target, the managed clone lives on the host and is bind-mounted into the container. Removing the container and its volumes therefore leaves the checkout, and Resume classifies the session as retained-container-missing, which repairs in place on the same target and refuses `--target local` with "Resume repairs the existing environment…". Simulating real target loss also requires removing the host-side clone, as a lost EC2 host would. The CLI reports that intended refusal as HTTP 500; that's pre-existing and recorded as a follow-up. Everything before Resume passed: live syncs published a generation (trigger `turn_settled`, Git ordinal, `repositories_covered`), the mirror permissions were 700, and the session became Error. Integrated validation: every targeted filter, clippy over nine packages, fmt, web unit 7 and deterministic Playwright 29 pass on master.
  Evidence: `.mj/agents/1669db5c5fb846f97e60324047a81026/` (resume-daemon.log, manifest.json, mirror-permissions.txt).

- Observation (end-to-end driver `tests/e2e/live_checkpoint_restore.py`, f44fb3c78, first full run): live sync published turn-settled generations, and the commit plus uncommitted edit were captured. Three product defects followed:
  - Preflight still read the pre-3.5 single-repository Git layout (`mirror Git metadata is incomplete`).
  - Same-target Resume after container-only loss failed with a relay `invalid command ID`.
  - `mj move` from a Podman container to local crashed the daemon with a stack overflow, reproducibly.
  Also, inside the container origin appeared unreachable, so captures used the cached-tracking-ref fallback with a stale notice. Each defect has its own fix slice.
  Evidence: `.mj/agents/f42ddba473e98913660ee868ed054fee/live-restore-run{4,5,7}/`.

- Observation (end-to-end, real loss, af65e765e): passes completely. Container and both managed volumes are removed; `resume --target local` restores the commit and the uncommitted edit; a transcript system notice reports the dropped container size; the agent's next reply recalls the established phrase; no transient archive remains. Retained-volume same-target recovery also passes (after c95074b60). Notices reach the user as transcript system items (`resume.rs` around line 1825, then `observation.rs` around line 1043, then `mj transcript`), not `mj notices`, which lists only cleanup notices.
  Evidence: `.mj/agents/cf75dc181f1eb57b36b358200d75a10a/real-loss-final/`, `.mj/agents/0b1dcc0f403cc4defd04c45bd88e0c70/live-restore-relay/`.

- Observation: the Milestone 2–3.5 landing broke ten tests that the per-milestone filters never ran (`controller::checkpoint`, `projection::`, store `ownership_tests`, a daemon suspend test, a release-workflow node test), plus a Windows-only dead-code lint. Two of them were real behavior regressions (idle restart settlement crossing completed turns; a test stand-in opening a second journal for the new second connection), the rest stale expectations of deliberate changes. Targeted filters chosen by the feature's own names miss neighbours that share the code path.
  Evidence: CI runs 47268255591 and 47268267236, nightly 47268267553; fix e0e363e11.

## Decision Log

- Decision: one checkpoint mechanism. A checkpoint is a published generation of the daemon's session mirror. Suspend, Move, Resume and recovery after target loss all use it, and bundle export uses its Git part. No separate snapshot path exists.
  Rationale: user direction. The shelved commit-snapshot design kept finding overlap and ordering bugs between two kinds of saved state.
  Date/Author: 2026-12-03, user.

- Decision: capture does not quiesce. Stopping processes, the untracked-file consent, aborting a merge or rebase, and sealing the relay belong to suspend's teardown. A live capture is crash-consistent per file, not a point-in-time image of the machine.
  Rationale: user direction; quiescence reconnaissance.
  Date/Author: 2026-12-03, user.

- Decision (supersedes "mirror the journal from the stream" and "restore installs a relay snapshot plus journal"): restore uses the existing seed path. Each sync exports only the five worker-owned fields (assessment_state, notification_stack, mailbox, native_use_evidence, pending_prompt_context), stamped with their relay ordinal S. At restore, the daemon builds the canonical session from its own store at that moment, frontier F atomic with the projection, adds the five fields, and writes a `RestoredRelaySeed` exactly as legacy archive restore does. There is no mirror journal, no daemon-side journal writer, no append inside `apply_event_page`, and no journal pruning. Legacy archives and mirror generations share one restore path, and only the source of the canonical session differs.
  Rationale: the advisor showed that a snapshot plus a rebuilt tail re-runs claimed prompts and violates open's retained-frontier and snapshot-ahead rules. The seed path is what Resume already uses, and its canonical session already comes from the daemon's projection.
  Date/Author: 2026-12-03, plan author (after advisor review and Prototype A).

- Decision: restoring from a mirror generation adds three steps before the seed is written, all in the daemon:
  1. **Settle the active turn.** If the projection has an active user turn, apply a synthetic `CommandInterrupted` for it through the projection's own transition, the same transition an interrupted turn takes, and persist it. Then build the canonical session from the settled projection; the shelved commit 8632213cf shows the technique.
  2. **Native-use evidence.** If F > S, set native_use_evidence to Unknown.
  3. **Mail.** Re-offer outbox rows accepted after S (`accepted_ordinal > S`) whose keys are in neither the seed's pending set nor its delivered set, by clearing all three acceptance columns so the outbox delivers them again. Rows with a NULL `accepted_ordinal` (they predate the column) and terminal failures are never re-offered. Restricting by ordinal matters because the worker keeps only 512 delivered keys, so an older delivered key absent from the seed doesn't mean it was undelivered.
  For mirror seeds, the archive checks that reject a Running execution or streaming items are skipped; the settled projection and the worker's `restarting` start handle them.
  Rationale: Prototype A's three gaps. Each fix uses an existing mechanism: projection transitions, Unknown evidence, and outbox delivery with worker dedup.
  Date/Author: 2026-12-03, plan author.

- Decision: archive and restore checks for mirror restores.
  - **Dropped:** Idle execution and no streaming items (`mj-core/src/archive.rs` around lines 983 and 1044); the ready-barrier exact-cursor and no-post-cut-turn checks (`mj-controller/src/controller/checkpoint/validate.rs` around lines 3–61); "worker capture equals controller frontier" (`latched.rs` around lines 618 and 807); "capture only under a checkpoint-only worker" (`capture.rs` around line 926).
  - **Kept:**
    - target-absence classification, the only fence against a second worker
    - no relay state already at the destination (`restore.rs` around lines 213–224)
    - content hashes, path safety and credential-free origins for native and Git artifacts, now carried by the generation manifest (`mj-checkpoint/src/archive.rs` around lines 2138–2208 and 2458–2533)
    - native relocation and per-harness content rewriting (`restore.rs` around lines 473–540, 585–724, 1188–1342 and 1418), which mirror restores must go through and not bypass by copying into the harness home
    - attachments restored and queue references checked before the seed (`restore.rs` around lines 256–280)
    - the native-continuity decision, the cross-harness handoff and the queue discard (`mj-controller/src/controller/resume.rs` around lines 2436–2497 and 3692–3733)
  Rationale: advisor review.
  Date/Author: 2026-12-03, plan author.

- Decision: sync runs at the end of every turn, after every commit, on worker attach, on the spot interruption notice, and at suspend. The worker detects commits by checking HEAD and refs after each completed tool call. Syncs extend the session actor's existing serialized task and pending flag (today used by project memory and shared with checkpoint, `mj-session-runtime/src/session_manager/actor.rs` around lines 6–59 and 370–411; `latched.rs` around line 167) rather than adding a second coordinator. Suspend's final sync, Move, restore and destroy go through the same owner, and restore and destroy cancel and await an in-flight sync first.
  Rationale: user ruling on triggers ("turn end + commit + suspend; commits will usually be mid-turn"); advisor review on ownership.
  Date/Author: 2026-12-03, user and plan author.

- Decision: the store row is the only publication point. Table `session_mirrors` (`session_id` primary key with cascade, generation number, capture ordinal S, publish time, `manifest_json` last) names the one published generation. No `current` pointer file exists. Each generation is built in a uniquely named directory and fsynced by the daemon before the row commits. Directories the row does not reference, and that have no live writer, are swept. One generation is retained, plus the one being built. A session with no generation yet (an old worker, no transport, first sync pending) is an explicit state that the UI and Resume report. Add `session-mirrors/` to the data-layout classification (`mj-core/src/config/layout.rs` around lines 109–150 and 217–225), so host migration carries it. `CheckpointMetadata` (`mj-core/src/state.rs` around lines 1481–1489, `deny_unknown_fields`) is not reshaped; the mirror reference lives only in the new table.
  Rationale: advisor review: a pointer file and a row would be two owners of one fact, the previous generation had no reader, and handoff mid-sync needs unique build directories.
  Date/Author: 2026-12-03, plan author.

- Decision: `session-mirrors/<session-id>/live/` is a reserved directory holding the AppendLog files, appended in place. A generation is its build directory plus the `live/` byte ranges its manifest references (exact filename and length). When an AppendLog file falls back to a whole-file send (replaced or truncated), the sync owner starts a new `live/` file under a new name rather than rewriting the referenced one. The sync owner is the only writer and cleaner of `live/`: after each publish it removes `live/` files the published manifest no longer references. The startup sweep never touches `live/`. Destroy and session deletion remove the whole `session-mirrors/<session-id>/` directory. Host migration carries it because the whole tree is classified.
  Rationale: appending in place is what makes AppendLog writes proportional to new bytes, and a published generation stays valid because its recorded lengths are prefix-stable.
  Date/Author: 2026-12-03, plan author (raised by the store and daemon slices).

- Decision: the Git part of a generation is captured live through a private index, as described in Milestone 1. If HEAD or the pinned refs moved during capture, only the working-state half is dropped (`working_state_skipped`); the refs and pack are kept, because pinned refs are immutable. A generation whose Git capture failed outright inherits the previous generation's Git part with its own capture ordinal. A checkout owner with no Git part at all is not publishable. Borrowed children have no Git part.
  Rationale: advisor review: "skip the Git part" had no representation in `restore_workspace_snapshot`, and skipping refs would starve the commit trigger in a session that commits steadily.
  Date/Author: 2026-12-03, plan author.

- Decision (provisional, pending Prototype B's measurement): native files are transferred by "ship what's appended". The worker sends the bytes past the last synced offset, after confirming that a hash of the previously synced prefix (or its tail) is unchanged. It sends the whole file when the file was replaced (new inode), truncated or rewritten. SQLite stores go through their online backup and are sent whole when changed. On the daemon, append-only files are appended in place, and the generation manifest records each file's synced length and hash, so a published generation stays valid while later appends land beyond its recorded lengths. Whole-file replacements are stored under content-addressed names. rsync is chosen instead only if the measurement shows large native files replaced or rewritten every turn.
  Rationale: the rsync evidence was not validated. Append-offset reads and writes only new bytes, needs nothing on targets, and works for native Windows daemons, where rsync would need a hard-to-reach system binary and rewrite whole changed files per generation.
  Date/Author: 2026-12-03, user and plan author.

- Decision (settles the transfer choice; supersedes the provisional append-offset decision and makes the conditional rsync decision inapplicable): mj uses its own sync engine, not rsync. The abstraction is a sync type per file, not per-harness code. The native-state selector (`mj-core/src/config/harness.rs` supplies roots; `mj-checkpoint/src/checkpoint/native_scan.rs` does per-harness selection plus security and sanitization passes, such as derived or sanitized SQLite and the Kimi registry) stays the single owner of which native state a harness has and how it is made safe. Its output gains a sync type per item, and says whether the item is a live file or a derived artifact produced into staging at Prepare time. The sync engine has exactly one implementation per type, with no per-harness branches:
  - **AppendLog:** send the bytes past the last synced offset after checking the hash of the previously synced prefix. Fall back to the whole file when the file was replaced (new inode), truncated or rewritten. On restore, trim to the last newline. Used for Claude's and Codex's JSONL and Antigravity's transcripts.
  - **CompressedAppendLog:** like AppendLog, but restore trims to the last complete zstd frame. Used for DSH's `.jsonl.zstd`.
  - **WholeFile:** send the file whenever its hash changed. Used for small atomically replaced state files such as DSH's `sessions/<id>.json`, the launch record and attachments.
  - **SqlitePages:** the page delta in the next decision. Used for Antigravity, OpenCode and mcode's metadata. Codex's goal state travels as the existing per-thread goal JSON (`mj-worker/src/checkpoint/codex_goal.rs` around lines 138–177) synced as WholeFile, so existing restore parsing is unchanged.
  A derived SQLite artifact uses SqlitePages computed on the derived copy. Adding a harness means extending the selector, never adding transfer code. The Git part and the five worker fields are produced by the worker into staging and synced as WholeFile.
  Rationale: Prototype B found no large file rewritten every turn (Codex and Claude append; DSH replaces only a ~100 KB file; SQLite page deltas are 32 KB–3 MB per turn even on a 506 MB database). Each type reads and writes only what changed, needs nothing on targets, and works on native Windows daemons. The user accepted the engine on the condition that the abstraction is the sync type, not per-harness branches.
  Date/Author: 2026-12-03, user and plan author.

- Decision: AppendLog identity and integrity checks are proportional to new bytes, never to file size.
  - **Worker:** an append is accepted when the inode is unchanged, the size is at least `from`, and the SHA-256 of the 64 KiB window ending at `from` matches the daemon's recorded `tail_sha256`; otherwise the whole file is sent.
  - **Daemon:** the manifest keeps a SHA-256 per 1 MiB chunk, and an append re-hashes only the last partial chunk and the new chunks.
  The window is a rewrite-detection window, not a limit. Replacement shows as a new inode and truncation as a smaller size. Only an in-place rewrite further back than the window, at the same inode and size, would be missed, and no tested harness does that.
  Rationale: hashing the whole prefix (worker) and the whole file (daemon) at each sync read 500 MB per turn for a long Claude log, defeating the purpose (raised by the daemon slice).
  Date/Author: 2026-12-03, plan author.

- Decision: SQLite native stores are synced by page delta, not whole backups. Inside one read transaction (a consistent snapshot, no copy), the worker reads the database's pages (page size from the header, typically 4 KiB), hashes each one, compares the hashes with those recorded at the last sync, and sends only changed and appended pages. On the daemon, each published SQLite file is an immutable base plus an ordered list of page-patch files (changed and appended pages with zero-based indices, plus the new page count). A sync writes only a new patch. When a file's patches total more than its base's size, the materializer writes a new base and references it alone, so storage and restore reads stay within twice the database size. Page hashes are kept per logical page and recomputed only for changed pages; no whole-file hash is taken. Readers see the logical database through the shared length-limited reader. Tailing the WAL (Litestream's approach) is rejected, because it requires stopping the harness's own checkpoints. Prototype B measures pages changed per turn for Antigravity and OpenCode.
  Rationale: Antigravity conversation databases reach 500 MB. A page delta sends roughly the changed bytes and costs one sequential read per sync on the target, mostly from page cache. Patch layers keep the daemon's writes proportional to changed pages on every filesystem. Reflink copy-on-write is cheap only on some Linux filesystems and falls back to copying the whole database on ext4, macOS and Windows.
  Date/Author: 2026-12-03, plan author (after the user asked how large SQLite backups get).

- Decision (conditional; applies only if the measurement selects rsync): rsync reaches session containers through an mj-owned mise layer placed on mise's global-config path, containing `[bootstrap.packages] "apt:rsync"`. `mj image build` bakes it in, and the post-clone "Install project tools" step (`mj-worker/src/worker_runtime/project_tools.rs`) installs it in containers whose image lacks it. Bare SSH hosts and the daemon's host get nothing installed; `mj doctor` and a session notice report a missing rsync. Existing running containers predate the layer, so they get a one-time root-exec install at first sync before the session is reported as lacking checkpoints. Other details:
  - The daemon runs the client, and the target runs `rsync --server` through an `--rsh` helper that receives a resolved argv and lease from the daemon (`mj-targets` container.rs around lines 987–1009, ssh.rs around lines 103–112; the old Move wrapper is in the parent of 75da0c2b).
  - Use `--checksum` for small state files, send names through `--files-from`, and stay within options openrsync accepts. Never combine `--inplace` or `--append` with `--link-dest` generations.
  - Decide how exit codes 23 and 24 are treated on a live tree.
  - The fact that native Windows daemons lose checkpoints goes to the user.
  Rationale: user ruling ("that's the right design if we do need rsync"); advisor review.
  Date/Author: 2026-12-03, user and plan author.

- Decision: restore trims every restored JSONL native file to its last complete, newline-terminated record before starting the harness. Prototype B confirms per harness that complete records end with a newline (otherwise the trim would drop a good record) and that the trim makes resume work.
  Rationale: a live copy of an append-only file can end mid-line, and mcode rejects a truncated last line.
  Date/Author: 2026-12-03, plan author.

- Decision: target-loss evidence for Resume:
  - **Removed host.** A host or target removed from mj's configuration counts as gone (port 0db5f4e78 from the shelved branch).
  - **AWS-terminated instance.** An EC2 instance the AWS API reports as terminated (or shutting down after a spot interruption) counts as gone.
  Both are classification only: Resume, which the user starts, may then restore elsewhere. Nothing resumes or replaces sessions automatically. Attach carries no worker incarnation, so target-absence classification remains the only fence against two workers. A host that is merely unreachable stays Unknown.
  Rationale: user rulings ("Yes, that should count"; "Yes, AWS-terminated = gone", with the note "you're not scope-creeping to autoresume are you?" — it is not). AWS's word is definitive in a way unreachability is not.
  Date/Author: 2026-12-03, user.

- Decision: on EC2 targets, the instance moves the keep directory to and from S3 itself, through URLs the daemon presigns. No IAM role or instance profile is created.
  - **Push.** At each sync trigger, the worker lists the keep directory's changed files and asks the daemon for presigned PUT URLs (multipart for large files) for exactly those, under the session's own prefix. It uploads straight to S3. Deletions are sent to the daemon, which deletes those keys.
  - **Restore.** The daemon presigns GET URLs, and the worker downloads.
  - **Order.** Pushes start only after a restore's pull has finished, so a fresh instance can never mirror its empty keep directory over the saved one.
  - **Credentials.** The daemon signs with the AWS credentials `mj ec2` already uses.
  - **Deleting the prefix.** Done by the daemon, since the instance may be gone, behind today's keep-discard consent (`capture.rs` around lines 985–999), when the session is suspended or destroyed. Suspend is the existing point at which the keep directory disappears.
  - **Default bucket.** Without configuration, the bucket is `mj-keep-<account-id>-<region>`, created on first use with public access blocked, default encryption, an abort-incomplete-multipart lifecycle rule, and versioning off.
  - **Overrides** on the EC2 target: `keep_bucket = "s3://bucket/prefix"` or `keep_bucket = "off"`.
  Keep data is not versioned with checkpoint generations; restore takes the latest.
  Rationale: user rulings: keep goes to S3 and checkpoints stay in the daemon; a zero-config default with overrides; presigned URLs, because an instance role would let any agent on the instance reach every session's prefix. The advisor's review asked for gated pushes and daemon-side deletion.
  Date/Author: 2026-12-03, user and plan author.

- Decision: on an EC2 spot instance, the worker polls IMDSv2 `/latest/meta-data/spot/instance-action` every 5 seconds, the interval AWS documents for interruption notices. On a notice it triggers the final sync of the checkpoint and the keep directory. Automatic replacement is a follow-up, not part of this plan.
  Rationale: about two minutes of warning is usually enough for a delta sync.
  Date/Author: 2026-12-03, plan author.

- Decision: the migration lands in two steps. Milestone 2 adds `session_mirrors` as a compatible revision, which an older daemon ignores; no journal gap is possible, because there is no mirror journal. Milestone 4, when suspend stops writing archives, raises the minimum compatible revision in the same transaction, because an older daemon would see a mirror-only session as having no checkpoint. Revisions 45 and 46 in `mj-store/src/database/schema.rs` (around lines 1282–1327) are the precedent.
  Rationale: advisor review.
  Date/Author: 2026-12-03, plan author.

- Decision: workers below the new relay protocol are never asked to sync. Suspend of such a session reuses the existing step that already upgrades an older worker before origin-delta capture (`upgrade_session_worker_for_suspend`, `mj-controller/src/controller/lifecycle.rs` around lines 1343–1365): once processes stop the worker is idle, the existing atomic idle replacement swaps it, and suspend then takes the final sync. If the upgrade fails, the session keeps running, suspend reports it, and `--without-checkpoint` is offered, as today. In practice, idle workers are already replaced automatically after an install, so this step only catches workers that stayed busy since the install.
  Rationale: backward compatibility means the new daemon can talk to an old worker (attach, prompts, stop); it doesn't give an old worker the new sync request. Keeping the quiesced capture for old workers would mean two checkpoint mechanisms indefinitely. The user questioned this step as fragile; it is existing behavior, not a new mechanism.
  Date/Author: 2026-12-03, plan author.

- Superseded decisions, kept for the record:
  - the daemon mirrors the journal from the event stream, and restore installs a relay snapshot plus journal (replaced by seed restore)
  - rsync as a pinned binary mj ships (replaced by host-provided, then by the conditional mise-layer decision)
  - SSH and EC2 bootstrap installing rsync (replaced by the mise layer and doctor reporting)
  - an mj-created instance role and profile for S3 (replaced by presigned URLs)
  - a `current` pointer file and retaining the previous generation (replaced by the store row and one generation)
  - "detecting a terminated instance through the AWS API is a follow-up" (now in scope as classification)


- Decision: mirror generations use the existing checkpoint collection's artifact paths and semantics for native files, the Codex goal store, attachments, reports and project memory (`mj-checkpoint/src/checkpoint/capture.rs` around lines 1445–1515), and restore relocates them with the existing code. In the mirror, every native artifact is stored as `native/<artifact relative path>`, a shared constant prefix that keeps them apart from `fields.json` and `git/`. Restore strips the prefix in one helper before handing paths to the existing relocation. There is no separate `launch/` namespace. The session's launch record is a file in the Git common directory (`mj/sessions/<session-id>/launch`). The live capture honors it as raw suspend capture does, limiting a raw checkout's capture to refs changed since launch. Restore doesn't need it, so it isn't synced. The worker's own `launch.json` is not checkpoint state; provisioning recreates it.
  Rationale: one naming scheme shared with archive restore (raised by the handlers slice).
  Date/Author: 2026-12-03, plan author.

- Decision: Milestone 3 restores a mirror generation by synthesizing a transient archive in the existing format and running the existing restore path. The archive's canonical session is built from the daemon's store at restore time and settled by the three restore-time steps. Its files are read from the generation through the shared length-limited reader, with each sync type's restore helper applied (AppendLog trim, CompressedAppendLog frame trim, SqlitePages reconstruction, WholeFile as is). Paths are mapped by stripping `LIVE_SYNC_NATIVE_PREFIX`, and the Git part comes from `git/`. The existing transfer, relocation, verification and seed writer are unchanged. No archive check is relaxed. Before building the canonical session, the restore settles all in-flight state in the projection, persisted: an active user turn through `CommandInterrupted`, and autonomous turns or open streams and tools through the same settlement crash recovery applies. The canonical session therefore always passes the existing validation, and the archive needs no marker and no schema change. The transient archive is never installed as a checkpoint, lives in a temporary directory removed on every exit path, and is swept at startup.
  Rationale: the advisor's review found that a narrower restore input would need a new worker spec, transport and entry point. Building an archive once per restore costs one pass over the session's files, and restore is rare.
  Date/Author: 2026-12-03, plan author.

- Decision: a restore operation acquires the session's sync slot once, right after lifecycle admission and before restore-source selection, and holds it through selection, verification, canonical preparation, archive synthesis and the restore. `restore_into_target` takes the held guard as a proof parameter instead of acquiring it. Preflight is read-only, runs outside the permit, and binds its receipt to the generation identity. The locked restore re-checks that identity and refuses with "run Resume again" if it changed. Canonical preparation, which persists settlement, runs only in the locked full restore. Receipts, notices and retry or cleanup records key on one `RestoreSourceId`: the legacy archive's (sha256, created_at) or the mirror's (build_dir, manifest hash). Synthesis builds repository metadata with the function suspend's capture uses.
  Rationale: a publish between selection and a late guard acquisition could remove the generation being restored (raised by the integration slice).
  Date/Author: 2026-12-03, plan author.

- Decision (revised): repository metadata is split by owner. The worker stages only the facts live Git knows, as `git/checkout.json` (`checkout_subdirectory` via `locate_checkout`), beside the Git snapshot metadata (head, refs, origin). The controller assembles the full `RepositoryMetadata` at restore from the session record (repository identity, destination, accepted bundle, primary repository, checkout kind, and the managed base if an OriginDelta restore needs it), plus those two files. There is no standalone capture-side constructor, and the worker's launch config lacks the daemon-owned facts. Queued wake prompts in the projection whose mailbox payload isn't in the seed's worker fields (wakes accepted in (S, F]) are dropped from the canonical session; their messages return through the outbox re-offer as fresh wakes.
  Rationale: capture-time metadata needs a live checkout. Wakes without payloads fail the seed builder, and the re-offer already redelivers them (raised by the integration and canonical slices).
  Date/Author: 2026-12-03, plan author.

- Decision: live capture currently covers only the primary repository (the worker's launch cwd). Milestone 3 records which repositories a generation covers. The selector treats a mirror missing any bundle repository as incomplete: it prefers a legacy archive if one exists, and otherwise restores what the mirror has, with a resume notice naming every repository not restored. Before Milestone 4 (when suspend stops writing archives), live capture must cover every repository in the session's bundle. The daemon passes the repository list (IDs and checkout paths, daemon-owned facts) in PrepareSync, and the worker stages `git/<repository-id>/…` per repository. This is a required slice, "Milestone 3.5: multi-repository live capture".
  Rationale: today's suspend captures every repository, so Milestone 4 can't regress multi-repository sessions. Restoring only the primary repository silently would lose work (raised by the integration slice).
  Date/Author: 2026-12-03, plan author.

- Decision (known limitation): restoring a raw-checkout session (the user's own repository, not a managed clone) from a mirror after its host is lost is refused with a clear "original checkout unavailable" message. The raw-to-workspace conversion path probes the original target and relies on live Git for its preview and retirement, and reworking it would expand scope. Managed clones and containers, the common case and the spot-instance case, restore through the archive-driven path.
  Rationale: the user's mandate is spot-instance safety, where sessions run in managed containers (raised by the integration slice).
  Date/Author: 2026-12-03, plan author.

- Decision (revised): a borrowed child's mirror (which has no Git part, since the checkout is the parent's) is not restorable on its own, and restore refuses with "this sub-agent shares its parent's checkout and can't be restored on its own". Today there is no Resume path for borrowed children at all (borrowed attachment exists only when they are created), and this plan doesn't add one.
  Rationale: keep to the mandate. Sub-agents are short-lived, and a borrowed-child restore path would be new capability (raised by the integration slice).
  Date/Author: 2026-12-03, plan author.

- Decision (Milestone 3.5 contract): `PrepareSync` carries `repositories: Vec<SyncRepository { id, checkout, primary, origin_override, cutoff }>`, the same per-repository capture inputs suspend supplies. The worker uses them for every repository, primary included. Before this, the worker passed no origin override for the primary, so cutoff workspaces, which have no origin remote, couldn't be captured. The controller derives the list with one function shared with suspend's layout and injects it into session-runtime as a provider installed on the session manager, the way the sync trigger is installed. The sync task calls it in its background task, so there is no dependency cycle. The manifest records a capture ordinal per repository's Git part, and an inherited part keeps its original ordinal.
  Rationale: cutoff workspaces need the accepted fetch URL as an origin override, the facts are daemon-owned, and session-runtime can't depend on the controller (raised by the Milestone 3.5 implementer).
  Date/Author: 2026-12-03, plan author.

- Decision: Milestone 4 scope includes every remaining place that decides from the legacy archive alone, because after Milestone 4 mirror-only stopped sessions become normal. These are the lifecycle verdict's Resume and Restart offers (`mj-daemon/src/daemon/verdicts.rs` around lines 359–371 and 402–405), the server's no-checkpoint refusal, SessionWiki's checkpointed transcript, legacy container-upgrade recovery (`resume/in_place.rs` `restore_legacy_container`), checkpoint export and the network-git checkpoint helpers. The final list comes from the fix slice's audit. The verdict stays a read of in-memory state, so a "has published generation" fact is kept on the in-memory session record, maintained by the publication owner.
  Rationale: before Milestone 4 no mirror-only stopped session exists (suspend still writes an archive), so these are not live defects yet (found by the fix slice's audit).
  Date/Author: 2026-12-03, plan author.

- Decision: keep-directory sync to S3 is on by default only for EC2 spot instances. Non-spot EC2 targets default to off, and the user can enable it with a checkbox in settings (the EC2 target's settings) and an equivalent CLI option on `mj ec2`. The same `keep_bucket` override still selects a custom bucket or "off". Other target kinds don't support it.
  Spot support already exists upstream (`origin/master` 5d9d346d5 and follow-ups): `mj ec2 create --spot [--spot-max-price]` requests a one-time Spot instance that is terminated on interruption, and the host record keeps `spot` and the Spot request ID. The default keys off that recorded flag. A reclaimed Spot instance is terminated, which the AWS-terminated classification treats as gone.
  Rationale: user ruling ("on by default for spot instances, not for others, we can have a checkbox in settings (and a cli option) to enable it for non-spot ec2"). The S3 copy exists for instances AWS can reclaim. On-demand instances rarely vanish, and storage costs aren't free.
  Date/Author: 2026-12-03, user.

- Decision: Milestone 4 adds a resume notice for mirror restores: "Restored from the live checkpoint taken at <published_at>; work after that time isn't included." Today's mirror restore emits only the destination-settings and omission notices, through the existing RecordNotice route into the transcript.
  Rationale: the end-to-end run showed the conversation continuing correctly, but nothing tells the user that the restore point predates any loss window (found while finishing the real-loss scenario).
  Date/Author: 2026-12-03, plan author.

- Decision: the daemon's Tokio worker threads get a larger stack in debug builds only (`#[cfg(debug_assertions)]`), sized from the measured worst case with headroom. The container-to-local Move crash is a pre-existing, debug-only overflow of cumulative nested poll frames. Unoptimized debug polls of the Move, checkpoint export and relay decoding each take 200–700 KB. The base commit 0c89ac158 crashes the same way, and a release build completes the same Move. Boxing futures shrank their stored size, but not their poll frames. Supervising each relay sync as a task grew the frames, and moving all relay decoding to the blocking pool would tax every production relay response. Release builds keep the default stack.
  Rationale: fix the debug crash without adding production cost (evidence from the Move-fix slice).
  Date/Author: 2026-12-03, plan author.

- Decision (supersedes "materialization runs in two phases" and the earlier abort-on-drop binding): the live-sync task is never aborted. Dropping or replacing the session actor cancels it cooperatively, and the task runs to its next cancellation point while keeping ownership of the session's sync-slot guard until it exits. Because the slot is per session and shared across actor instances, a replacement actor's sync, and any restore or destroy, waits for the slot. A blocking write or publish already in flight therefore always finishes before anyone else can truncate `live/` or publish. Daemon handoff stays safe: dropping the Tokio runtime waits for blocking-pool work, so the old daemon's last write lands before it exits, and the startup sweep (new process only) never touches `live/`.
  Rationale: the race in review rounds 3 and 4 existed only because abort released the guard while blocking work continued. Abort-on-drop was added to keep a writer from outliving its actor, a concern the runtime's shutdown semantics and the startup-only sweep already rule out. Two attempts at the two-phase refactor stalled on its size; not aborting makes the race impossible by construction with a small change.
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-ups from review round 5, overridden for the Milestones 1-3.5 push):
  - **Before Milestone 4 lands (required):** sessions attached to a plain, non-Git directory must publish native-only generations with no Git part. Today live sync converts `PlainDirectory` (`mj-controller/src/controller/checkpoint/layout.rs` around lines 67–74) into a required Git checkout and never publishes for them. That's not a regression while suspend still writes archives, but Milestone 4 can't drop archives until it's fixed.
  - **Follow-up:** Resume preflight should pin or re-read the generation if a concurrent publication removes the build it is reading (`mj-controller/src/controller/resume.rs` around lines 576–588). Today it fails transiently, a retry succeeds, and the locked restore re-verifies.
  Rationale: per AGENTS.md, after several review rounds with only P2 edge cases left, push the reviewed checkpoint and track the rest.
  Date/Author: 2026-12-04, plan author.

- Decision (Milestone 4 structure, from the switchover reconnaissance `.mj/agents/6d93bf8b5ecf7357bf33d2f313517047/m4-switchover-map.md`): Milestone 4 lands as independent slices first, then the switchover, then retirement with the floor raise in one landing. The independent slices are plain-directory native-only generations; removed-host and AWS-terminated classification; server availability, container-upgrade admission and in-place container recovery; checkpoint Git export, bundle export and the provisioning network-Git helpers; SessionWiki discovery and transcripts; and an awaitable final live sync. The switchover slice then makes suspend (including automatic close and parking, which share its path) and cross-target Move take a final sync instead of the latched capture. The last landing removes capture-only code and raises the floor to 173 together with the first mirror-only suspend.
  Rationale: the single latched-capture call site (`lifecycle.rs` around line 1546) also serves Restart, session handoff, automatic close and recovery, and the checkpoint barrier doubles as the idle workspace lease for worker replacement, container upgrade, sub-agent parking, child closure and a server API. Deleting the quiesced path wholesale would break those, so retirement waits until every caller is switched or deliberately kept.
  Date/Author: 2026-12-04, plan author.

- Decision: the final live sync is an awaitable request to the existing sync owner, not a second capture path. `SessionManagerControl::final_live_sync(session_id, trigger) -> Result<FinalSyncReceipt { generation, worker_fields_ordinal, published_at_ms }>` runs through the session actor's slot and `live_sync_run.rs`. The satisfying run must start after the request (an in-flight periodic run is awaited, never aborted, and later ordinary triggers can't displace the final trigger). In a final run, a repository-provider error fails the sync, an old worker fails clearly, publication waits until the daemon's projection has applied the worker's journal through S, a Stale outcome is an error, and a cleanup failure after the row commits still returns the receipt.
  Rationale: the reconnaissance found no awaitable request; `schedule_live_sync` is fire-and-forget, coalesces into whatever run is in flight, and turns provider errors into an empty repository list. A final generation that predates the stop, covers fewer repositories or lacks projected events would lose work at teardown.
  Date/Author: 2026-12-04, plan author.

- Decision: the old-worker upgrade keeps today's position in suspend, after cancelling the active turn and before requesting stop (`lifecycle.rs` around lines 1340–1370). The plan's earlier wording ("stop processes, then upgrade") is superseded.
  Rationale: reordering would need proof that a stopped worker can still be idly reserved and replaced; keeping the existing order reuses a tested path, and the replacement worker supports `PrepareSync`.
  Date/Author: 2026-12-04, plan author.

- Decision: retirement keeps every non-capture use of the checkpoint barrier (the idle workspace lease in `checkpoint/workspace_lease.rs` and its worker, relay, journal and protocol backing) and the worker protocol variants that old workers and persisted replay need. It removes capture-only prestage and packing once no caller remains, and `install_rsync_plan` (`mj-targets/src/targets/bootstrap.rs` around line 409), which has no production caller. Restart, session handoff and history-only layouts switch to a final sync plus mirror restore when the restore side can consume a synthesized archive for that layout; any caller that can't is reported before its capture code is removed.
  Rationale: reconnaissance caller audit.
  Date/Author: 2026-12-04, plan author.

- Decision: the resume notice "Restored from the live checkpoint taken at <published_at>; work after that time isn't included" is suppressed only when the restored generation is sealed: the store marks it in the same transaction that completes the suspend or Move teardown after that generation, and any later publication replaces the row and so the seal. The seal column is added in the breaking revision 173. A manifest trigger of `suspend` or `move` alone does not suppress the notice.
  Rationale: a failed suspend that restarted the session, followed by failed periodic syncs, would leave a `suspend`-triggered generation that no longer covers the session's work (reconnaissance).
  Date/Author: 2026-12-04, plan author.

- Decision: AWS instance state is queried only in the user-initiated Resume or Move classification, never from periodic target observation or retirement. A session whose EC2 instance terminated keeps an active stored state, so the dashboard won't offer Resume by itself. Today `mj resume` returns early for any durable Running session (`mj-daemon/src/daemon/resume.rs` around lines 149–155), and the controller refuses Running (`mj-controller/src/controller/resume.rs` around line 2481). So Resume and Move admission changes: a Running session whose worker isn't attached (asked of the session manager) runs the target-loss classification. If the target is confirmed gone, it goes through the same loss transition observation uses for removed hosts, then the normal Resume continues. If the result is Unknown, the user gets a message naming the exact next step (destroy or remove the host, then resume again). An attached Running session keeps the early return. The dashboard offer for reclaimed Spot instances comes from Milestone 5's interruption watcher, which reports the notice to the daemon.
  Rationale: background AWS polling would add credential, cost and rate-limit exposure to every daemon, and the user ruled classification only (verdict gap reported by the classification slice: `mj-daemon/src/daemon/verdicts.rs` around lines 355–370 return Active for an active stored state before recovery checks).
  Date/Author: 2026-12-04, plan author.

- Decision: one controller function prepares a restorable archive from a mirror generation (canonical session from the store, repository templates, `synthesize_mirror_archive`), taking the sync-slot proof token so exclusion spans selection and reading. Resume, in-place container recovery, the stopped-session Git export and bundle export all call it.
  Rationale: three slices independently needed the block in `resume.rs` around lines 2631–2652; copies would be the same interpretation in several places.
  Date/Author: 2026-12-04, plan author.

- Decision: the switchover slice owns every remaining archive-only decision in the suspend, Move and Restart paths found by the readers audit (`.mj/agents/0e2aa74278c6d5cd2281555ecd581bc8/m4-audit.md`). In `move_session.rs` these are the stopped-source recovery guidance (around line 241), the targetless rollback's Stopped-versus-Lost choice (5127), forward queue admission (5170), Move preflight's bundle and queue verification (5488) and the destination repository preflight (5524). In `lifecycle.rs` they are the `--without-checkpoint` confirmation and clone-retirement prerequisite (2785) and deferred cleanup's clone-retirement prerequisite (3085). In `mj-daemon/src/daemon/restart.rs` (around lines 481–487, 743–752 and 902–918) the restart seal and legacy recovery persist and compare only the archive SHA. Each must take the selected restore source and its identity from `select_restore_source` and carry that identity through the operation's durable intent. The client and dashboard readers (`mj-client/src/daemon.rs` around line 1143, `mj-tui/src/dashboard_input.rs` around 819 and 854, `mj-tui/src/render_changes.rs` around 397) get their own slice and ask the daemon's recovery fact and the generation's publish time.
  Rationale: one owner per fact; after suspend stops writing archives, each of these would treat a mirror-only session as having no recovery copy.
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-up, #1759, not blocking Milestone 4): projection repair (`mj-session-runtime/src/session_manager/standalone.rs` around line 895) seeds a lost daemon projection from the legacy archive's canonical transcript, or else replays the relay from genesis. A mirror generation holds no canonical transcript, so a mirror-only stopped session whose daemon projection is lost can't be repaired. Whether generations should also carry a compressed canonical snapshot is decided after Milestone 4, with a size measurement.
  Rationale: projection loss is rare and a pre-existing failure mode for archive-less sessions; adding the snapshot to every sync costs bytes on each turn (readers audit).
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-ups, #1758/#1759/#1760, from the Milestone 4 independent batch's review rounds, overridden to push): the displayed recovery age (`SessionRecord::latest_recovery_copy_at_ms`) should come from the daemon's selected source, because a mirror missing a repository loses to an older legacy archive in `select_restore_source` while the display shows the mirror's time; mirror archive preparation for a stored Git export (`mj-daemon/src/server_runtime/api.rs` around lines 512–515) should observe the export's cancellation, since today an abandoned export keeps the sync slot until preparation finishes; the in-place Restart path must use the source identity verified in the Restart intent (folded into the switchover slice). The real-worker staging-release test (`final_live_sync_real_worker_bulk_publishes_and_disconnect_releases_staging`) timed out once at host load average about 500; no lost release was found and 35 later runs passed, so it stays under observation rather than marked fixed.
  Rationale: AGENTS.md: after several review rounds with only P2 edge cases left, push and track.
  Date/Author: 2026-12-04, plan author.

- Decision (supersedes the 2026-12-04 rulings that a Move from a confirmed-gone source runs as a Resume with a recovery confirmation): there is no recovery Move. Move preparation for a source confirmed gone returns no Move plan; it names the recovery copy Resume would use and its time, and the exact `mj resume <session> --target <destination>` command, through the existing MovePreparation notice field, and Move admission refuses with the same message without a loss transition. Resume onto another target is the one recovery operation.
  Rationale: three review rounds kept finding Move-specific defects in the recovery path (queued work discarded despite Start, retained in-place Move operations blocking it, policy changes surviving a failed provisioning). It duplicated Resume with a second set of semantics; one mechanism per job.
  Date/Author: 2026-12-04, plan author.

- Decision: removing a machine from the configuration counts as the user's assertion that the host is gone (user ruling 2026-12-03), so the loss classification does not fence worker reconnection and does not revalidate the configuration through retirement; those two review findings were overridden. Configuration evidence never triggers automatic discard (the session stays Lost or Error for the user), a rename that keeps the same host is not a removal, and an explicit destroy classifies under its own admission. AWS-terminated evidence is physical; a terminated instance can't reconnect. Follow-up if removal must also be safe against a live host: a session-manager fence reservation serialized with actor spawn and retirement, interrupting in-flight connects, held until the committed sessions are no longer reconnect targets, with every affected session's loss committed in one revision-checked write.
  Rationale: the fence needs manager-level ownership changes disproportionate to a user-asserted state, after three review rounds (AGENTS.md: step back when reviews keep finding problems).
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-ups, #1759/#1760, from the suspend switchover review): Resume's own selection can still choose a newer mirror whose files fail verification over a verified older legacy archive (only the `--without-checkpoint` and clone-retirement decision use the verifying selector); an interrupted cleanup (Destroying) whose recorded generation is missing or superseded only offers destroy, with the message naming any surviving archive, instead of a recovery path; borrower `StopSubagent` and automatic stopped-session cleanup still start children before their final admission recheck; the old-worker-upgrade-then-sync suspend path has no end-to-end run (it needs a separately built older worker). Policies other than OriginDelta and OriginDeltaCutoff (raw attached checkouts, history-only, archive reuse) and cross-target Move, Restart and session handoff still use the latched capture.
  Rationale: rare states or scoped follow-ups after several review rounds; each names the next owner.
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-ups, #1759/#1760, from the unified-selection review rounds, overridden to push): export ranking should require the primary repository it consumes; candidate verification should include `validate_mirror_git_preflight`; retained-container repair for a session without native history should not require a usable recovery copy; the two rare repair paths still verify a copy twice; the startup draft-recovery test may expose a real ordering race between the SQLite commit and the published in-memory snapshot (`load_startup_deliveries` versus `session_draft_input`), not reproduced.
  Rationale: P2 edge cases after six review rounds (AGENTS.md).
  Date/Author: 2026-12-04, plan author.

- Decision (user rulings 2026-12-04, supersedes the suspend-switchover scope that kept raw attached checkouts, history-only and archive-reuse on the latched capture): (1) restoring an existing raw-checkout session (the user's own repository, not a managed clone) from its legacy archive after its host is lost stays a non-goal; (2) live checkpoints of raw-checkout sessions should support restore after host loss unless that is a massive scope increase, which a reconnaissance slice measures before implementation; (3) history-only sessions are history only, so they publish native-only generations like plain directories and switch to the final sync; (4) sessions whose worker can't be upgraded to a live-sync worker are not supported for checkpointing: suspend refuses clearly and offers `--without-checkpoint` instead of keeping an archive path for them. Archive reuse is an optimization inside archive capture and disappears with it. With these, every caller can leave the latched capture, so it is removed.
  Rationale: user ("restoring old raw session after host is lost is indeed a non goal; but new checkpoint code should support this unless it's a massive scope creep; history only sessions are by definition history only; ... i think i'm fine if the answer is like 1a (sorry, not supported)").
  Date/Author: 2026-12-04, user.

- Decision (final switchover, from `.mj/agents/b803a069a177d869d559a9efad7b152f/m4-final-switchover-map.md`): cross-target Move, Restart and in-place session handoff take the same `take_final_checkpoint` call as suspend. They already share `suspend_session_controlled_with_manager`, so `final_sync_route` covers every caller and the latched branch is deleted. Only what happens after capture differs by operation: suspend tears down after the verified generation; Move records its recovery session and leaves the source to the Move phases, with the `DestinationOwns` fence unchanged; Restart and handoff keep the target in `Closing` and return. One durable fact names the generation an in-flight lifecycle operation captured: the existing per-session intent row in `session_suspend_generations`, kept under its stored name, records the final generation for whichever lifecycle operation owns the session. MoveOperation JSON and the Restart intent get no copy of it. Readers (Move destination preparation and Restart's in-place restore) read that row and use the mirror only if its current generation is that one, with the same identity check suspend teardown uses. `session_mirrors` keeps only the latest generation. While the intent row exists, nothing can supersede it: the installed worker is stopped and the sync exclusion is held. A rollback clears the row before the source restarts. A mismatch is therefore an invariant failure, reported as an error and never restored from. Restart and handoff capture a full generation covering every bundle repository, not a metadata-only one. With delta sync this costs about the new bytes, the generation becomes the session's full recovery copy, and the question of a native-only handoff replacing an older full copy no longer arises. In-place restore restores native data from that generation and keeps the retained checkout. Archive-based Move and Restart intents written by older builds keep their archive readers for replay. A new breaking store revision raises the floor, so an older daemon refuses a store holding a mirror-only Move or Restart intent. Raw-checkout Move from a reachable SSH host follows the switchover as its own slice: target-aware inspection and preview, then the existing mirror conversion path.
  Rationale: the map found one remaining latched call site serving all of these operations, and per-operation identity copies would give the same fact two owners. A full Restart generation removes the retention tradeoff the map left open.
  Date/Author: 2026-12-04, plan author.

- Decision (switchover implementation rulings): a non-final publication commits only if the session has no intent row. The check runs in the same store transaction that replaces the `session_mirrors` row; otherwise the run is skipped quietly (debug log, no requeue). Final publications are unaffected. Rollback order stays `record_restart`, then worker start, then the Running transition. The operation that wrote the row clears it at its own commit boundary, in the same transaction: suspend with the seal, a rollback with the restored Running state, Move at queue admission after `DestinationOwns` (once the pinned generation has been read for the queue), and Restart when its in-place restore completes. A state-based delete would unfence ordinary syncs when the Move destination first writes Running, before `DestinationOwns`. The fence makes the window between worker start and that transition harmless, including after a daemon crash. Move keeps its phase-driven recovery: Capturing recovery re-runs the final capture, and later pre-`DestinationOwns` phases restore a generation that can't have been superseded. The interrupted-close handler takes the forward path's `SourceTargetDisposition` and shares its post-capture tail. With `RetainForInPlaceSwap` it verifies and returns with the target retained, so the Restart continuation decides from the same facts as interrupted suspend instead of its archive-SHA predicate (kept only for legacy intents).
  Restart, both explicit and automatic, keeps its non-quiescing SessionHandoff shape: the barrier is held through the worker's cut-checked Close, and only the capture step becomes the final live sync of a full generation, with the leased connection handed to the session actor for the sync and back. Close is right for Restart because the in-place restore starts a new worker and never resumes the sealed journal. Restart recovery decides from the worker's durable Close status, through the query the old SessionHandoff recovery used. With the row present and the worker Closed, the in-place restore proceeds. With the worker not Closed (for example after a daemon crash between recording the generation and Close), the cut did not commit: the row is cleared in the transaction that restores Running, and recovery continues the accepted Restart intent with a fresh final capture. This supersedes the earlier "report the Restart as interrupted" ruling, because an accepted Restart is durable daemon work that recovery must not strand. Restart verification covers native data and generation identity only, since Restart keeps its checkout and never restores repositories. The final capture upgrades workers below relay protocol 105 first, so report directories always reach the generation. An unknown status fails visibly and keeps the row. Suspend and cross-target Move quiesce first and then sync, and Move never closes its source before `DestinationOwns`, so the source stays restartable. Tracked follow-up, pre-existing: the quota Move's quiescence request (`OriginDeltaSuspend::request_stop`, `origin_delta.rs` around lines 756–789) carries no barrier cut, so autonomous work that starts after its idle check can be stopped.
  Rationale: one serialized decision point makes supersession impossible to express, where moving the deletion earlier would have given up crash-recovery ownership. One handler with the disposition as input avoids a second rollback predicate.
  Date/Author: 2026-12-04, plan author.

- Decision (local-path origins, found by the chaos runs): a managed clone of a project without a network remote records an OriginDelta against the local source path, in both legacy capture and live capture. Resume has refused local-path origins since cc063ae50 (2026-11-22), so before the switchover such a suspend tore down a session that Resume then refused. The switchover's pre-teardown verification turned that into a refused suspend. Isolated provisioning already requires network URLs (`ProjectBundleSpec::validate`), so these sessions exist only on targets that can see the source path. One shared predicate over (origin, destination) now decides both verification and Resume preflight, for mirrors and legacy archives. A network origin keeps the network-URL check. A local path passes only when the destination is the host that owns the path and the path there contains the delta prerequisites; restore then uses the existing worktree seeding from `source_repository`. Any other destination is refused with the reason and the target that can take the session. Suspend verifies against the session's own target, so it succeeds. Live syncs stay deltas, with no self-contained capture.
  Rationale: verification and restore must agree on what is restorable, and a self-contained pack would resend the whole history on every changed generation, because the Git part syncs as a WholeFile. The operator was away; this follows the recommended option, narrowed after provisioning showed that bundling the base would not help.
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-ups, #1757/#1758/#1760, from the local-origin review rounds, overridden to restore master CI): verification and restore seeding should share one origin-resolution helper so they interpret the recorded string identically, covering file URLs with `..`, relative origins in generations published before absolute recording, and a probe through the clone transport (for example `ls-remote`) rather than `rev-parse` discovery, which can find an enclosing repository. The prerequisite probes should run as one `cat-file --batch-check` invocation, off the async worker, together with the existing pre-stop verification follow-up. An existing origin containing `..` is canonicalized at capture, so an insteadOf or pushInsteadOf prefix written with `..` stops matching. The chaos case `live_sync_worker_prepared` timed out before reaching its worker hook on master and needs a rerun and diagnosis. Pre-existing gap: `final_live_sync` releases the actor's sync slot before the caller writes the intent row, so an ordinary sync in that window makes the capture fail verification and roll back. That failure is visible and safe, but spurious. The fix is ownership: the receipt carries the slot guard to the caller.
  Rationale: three review rounds on path-spelling corner cases; none is a regression, since every local origin was refused before.
  Date/Author: 2026-12-04, plan author.

- Decision (sub-agent reports in live generations, found while retiring capture code): live sync collected supplemental artifacts with no explicit report directories. It scanned only `launch.cwd/.mj/subagent-reports`, and nothing at all for handback-tool launches. The retired capture used the environment's durable report obligations, including moved report directories and reports owned by independently provisioned children. Since the suspend switchover, published generations could therefore miss reachable reports. PrepareSync now carries the report directories from the same controller-installed provider that supplies its repositories, in a field defaulted the same way, and the worker passes them as explicit directories.
  Rationale: report directories, like repository lists, are daemon-owned facts, so the daemon passes them; old live-sync workers ignore the field and keep today's behaviour.
  Date/Author: 2026-12-04, plan author.

- Decision (tracked follow-up, #1754, from the formal-verification session's restore-page audit, `/home/jonathan/Projects/mjolnir/.mj/clones/060f5cdf7531dc1e98cc1a6fe68ea78e/.mj/agents/54d22d1425194b50a2de6a7f77b066de/restore-page-verification.md`): the projection writer accepts an observation page whenever the ordinal and previous digest match (`mj-store/src/database/materialized.rs` around lines 2609–2658), with no worker identity or projection generation. After a mirror restore rebuilds the projection at cut C, a page that the superseded worker produced right after C carries C's digest as its predecessor, and it passes if it commits after the save. Such a page changes transcript items. The exposed window is mainly target loss with a write already in flight; the store race is confirmed, the production timing is not. Planned fix: one durable projection generation in the store, advanced atomically with the restore's projection replacement. Each connection captures it before fetching pages, and each page transaction compares it with the durable value before writing. It lands after the final switchover.
  Rationale: the fence makes stale pages impossible to express; it is a separate change from the switchover.
  Date/Author: 2026-12-04, plan author.

- Decision (user, 2026-12-04, after the third review round): each repository's origin is recorded when the lifecycle operation is accepted, in that operation's acceptance record (the session's `closing_consent` for Suspend, the MoveOperation for Move), as observed by the acceptance preflight, and the final capture uses it as the per-repository origin override regardless of the checkout's current configuration. "No origin" is therefore decided once, at acceptance. A managed clone without an origin is refused there by the existing missing-origin blocker, so a `Retained` entry describes only checkouts that the operation keeps (raw attached checkouts and Restart).
  Rationale: round 3 found that a managed clone losing `origin` after acceptance became `Retained`, passed verification and was torn down without a Git copy. Reading the origin once removes the second read whose disagreement caused it (user: "the right fix is to record origin at time of acceptance").
  Date/Author: 2026-12-04, user.

- Decision (user, 2026-12-04, supersedes the Restart shape in "switchover implementation rulings" for environments that Restart keeps): a Restart that keeps its environment and native files takes no final capture and does no mirror restore. It replaces the worker in place through the existing idle-admitted worker replacement: automatic Restart defers when busy, and explicit Restart cancels the turn first. The CLI already defines Restart that way ("Restart a running session's agent (replaces pre-release workers in place)"). The replacement keeps the journal, native files and checkout. Profile and harness changes belong to in-place Move. Ordinary Restart uses `LifecycleKind::Restart` admission (so graceful daemon handoff waits for the swap) plus `worker_restart_intents` without writing a `session_restarts` row; an unexpected daemon crash before stopping the old worker retires the unstarted swap cleanly via `observe_worker_restart_outcome` without changing its contract. Legacy container-upgrade and recreation Restart intents keep their readers for replay only. Only a Restart variant that recreates the environment, if one exists, keeps the final capture and the in-place restore. The Restart-specific mechanisms added by the switchover (sealed-cut Close, Closed-to-Idle settlement, recovery from the worker's Close status, pin release on cancel, native-only verification) are deleted wherever they lose their callers.
  Rationale: Restart keeps its target, so there is nothing to checkpoint; four of the review findings came from the Restart capture path (user: "Restart keeps its target ... seems straightforwardly correct to also do this").
  Date/Author: 2026-12-04, user.

- Decision (tracked follow-ups, #1760, from the chaos-tooling review rounds): the post-publication crash case should also pause a replacement publication so that cleanup of a previous build is interrupted; the soak's turn-freshness check should tie the generation to the completed turn's worker frontier rather than to any newer generation; the soak should also compare the restored Git index entry and HEAD after each suspend and resume, not only the working-tree file.
  Rationale: P2 coverage extensions after three review rounds on test tooling.
  Date/Author: 2026-12-04, plan author.

## Outcomes & Retrospective

Not started.


## Context and Orientation

A target is where a session runs (`mj-targets`, `mj-core/src/targets.rs`): local, Podman container, or SSH (bare hosts, and EC2 hosts created by `mj ec2` in `mj-cli/src/ec2.rs`, whose sessions run in containers). The worker root is the per-session directory on the target where the worker keeps its files. The harness home is the per-session directory where the harness keeps its native session files. Each harness's native file selection is defined in `mj-core/src/config/harness.rs` (around lines 1435–1445) and `mj-checkpoint/src/checkpoint/native_scan.rs`. SQLite stores are copied with SQLite's online backup there (around lines 812–867), and credentials are excluded by selection.

Relay and projection: the worker records session events in a journal and sends them to the daemon as ordered event pages (`mj-worker/src/relay/replay.rs`). The daemon applies them to its projection, the materialized transcript and session state, in `StandaloneSession::apply_event_page` (`mj-session-runtime/src/session_manager/standalone.rs` around lines 810–822 and 1107–1141). A turn's end is visible there as a newly projected `HarnessTurnSettled` or `CommandCompleted { outcome: Prompt { .. } }`, the predicate the project-memory trigger already uses. The session actor runs one serialized background task with a pending flag for project memory (`mj-session-runtime/src/session_manager/actor.rs` around lines 6–59 and 370–411).

Canonical session and seed: `CanonicalSessionSnapshot` (`mj-core/src/archive.rs`) is the harness-independent conversation record. `canonical_session_from_materialized_owned` (`mj-transcript/src/projection/materialize.rs` around lines 310–374) builds it from the projection plus five worker-owned fields. At restore, `RestoredRelaySeed` (`mj-core/src/relay.rs` around lines 463–508), written by `mj-checkpoint/src/checkpoint/restore.rs` (around lines 213–233), starts the worker from that frontier. A seeded start sets `restarting` (`mj-worker/src/worker_runtime/unix.rs` around lines 2169 and 2266), which emits `SessionRestarted`.

Today's checkpoint: `suspend_session_controlled_with_manager` in `mj-controller/src/controller/lifecycle.rs` stops processes, and `latched.rs` freezes dispatch and builds an archive with `mj-checkpoint/src/checkpoint/capture.rs`. The archive holds the Git delta (`mj-checkpoint/src/snapshot.rs`), the canonical session, native files, attachments, reports, project memory and the Codex goal database (`mj-worker/src/checkpoint/codex_goal.rs`). Resume restores it through `mj-controller/src/controller/resume.rs` and `restore.rs`.

Store: `mj-store`, migrations in `mj-store/src/database/schema.rs`, revision constant in `mj-store/src/database.rs`. The mailbox outbox (`mj-store/src/database/mailbox.rs`) retries only rows with `accepted_at IS NULL`.

Shelved work worth reading for technique, on local branch `commit-snapshots`:
- the live, non-mutating Git capture with ls-remote exclusions, tracked-only stash rebuild and `CaptureGit` (a894fe2b8, 31d6fa7d4)
- interrupted-turn settlement through projection transitions (8632213cf)
- removed-host classification (0db5f4e78)
- the turn-settled predicate extraction (505ea7067)
Port them; don't cherry-pick wholesale.


## Plan of Work

Prototype B (in progress) decides two things: whether each harness resumes from a live copy, with and without the JSONL trim, and how native files change per turn. Its measurement classifies each file's change per turn as appended, replaced, truncated, rewritten or unchanged, and computes the bytes append-offset would send. Its result fixes the transfer decision before Milestone 2.

Milestone 1, live Git capture. In `mj-checkpoint/src/snapshot.rs`, add a live mode of the origin-delta capture that never stops processes, never asks for consent, and never aborts anything:
- **Runner and cut:** wrap the runner in `CaptureGit`, pin refs once, and capture tracked working state through the existing private-index stash path.
- **Consistency check:** afterwards, verify HEAD and the pinned refs. If they moved, drop only the working-state half (`working_state_skipped`) and keep the refs and pack.
- **Operation in progress:** record HEAD and refs only, with a notice.
- **Never saved:** untracked files.
- **Exclusions:** ls-remote with no fetch, falling back to the existing `origin_exclusions` policy with a stale notice.
- **Stash entries:** rebuilt as tracked-only commits.
- **No retry loops:** a failed capture is reported, and the next trigger tries again.

Milestone 2, mirror and sync:
- **Store:** add `session_mirrors` as a compatible revision.
- **Mirror directory:** `session-mirrors/<session-id>/<unique build id>/`, holding `fields.json` (the five worker fields and S), artifact files under the existing checkpoint collection's artifact paths (native session files, the Codex goal store, attachments, reports and project memory, exactly as `mj-checkpoint/src/checkpoint/capture.rs` around lines 1445–1515 names them) and `git/` (metadata JSON and pack), plus `manifest.json` (every file's length and hash, S, Git notices, the trigger). With append-offset, append-only native files live in one tree, appended in place. The manifest records the published lengths, and whole-file replacements use content-addressed names.
- **Worker side:** a new relay request `PrepareSync`, handled off the relay lock like deferred Attach, writes the five fields with S (read under the worker's own relay lock, without pausing dispatch), SQLite backups and the Git capture into `<worker root>/sync-staging/`. For each selected native file it returns the identity (inode, size, prefix hash) the append-offset protocol needs. `ReadSyncRange` serves byte ranges on the bulk relay connection, which already exists so that prompts and cancels aren't blocked, sized under the 8 MiB frame. `ReleaseSync` clears staging.
- **Triggers:** extend the session actor's serialized task with sync triggers (turn-settled, the worker's post-tool-call ref-change report, attach, spot notice, suspend), coalescing into one rerun.
- **Daemon side:** after transfer, the daemon fsyncs and commits the row.
- **Reporting:** expose the generation's publish time on session detail.
- **Protocol:** the new relay protocol version gates the new requests, so older workers are never asked.

Milestone 3, restore through the seed path. When the session's latest checkpoint is a mirror generation, Resume, Move and recovery:
- build the canonical session from the store at restore time
- apply the three restore-time steps (settle the active turn, Unknown evidence when F > S, re-offer mail)
- transfer native files and launch state to the destination through the existing relocation and per-harness rewriting code, trimming JSONL first
- restore Git with `restore_workspace_snapshot`
- write the seed
The worker starts as after a crash. Legacy archives keep their path, which shares the seed writer.

Milestone 4, switch over:
- **Suspend:** stop processes, run teardown consents, final sync (upgrading an old worker first), then teardown. No archive.
- **Move:** stop the source, final sync, restore on the destination. Same-target Move stays non-transferring.
- **Bundle export:** reads the generation's Git part.
- **Removed:** the quiesced capture path (checkpoint barrier holds for capture, staging and prestage, archive packing for suspend) and `install_rsync_plan`. Keep what legacy restore needs.
- **Target-loss classification:** port the removed-host classification, and add AWS-terminated classification by querying instance state in the EC2 target's resume classification.
- **Store:** raise the minimum compatible revision.

Milestone 5, keep on EC2 through presigned URLs, as in the Decision Log: a daemon presign endpoint scoped to the session's prefix, worker push and pull with the pull-before-push gate, daemon-side deletion behind the keep consent, default bucket creation, overrides, and the spot-notice watcher.

Milestone 6, end-to-end as in Purpose, in the isolated instance `live-ckpt`, plus a simulated interruption on an EC2 spot test instance (AWS FIS's "send spot instance interruptions" action, or a stubbed metadata endpoint).


## Concrete Steps

All commands run from the repository root on the dev profile, outside the sandbox. Cargo package names are prefixed `brokk-` (for example `brokk-mj-worker-runtime` for `mj-worker/`). Per milestone, run that milestone's targeted tests (`cargo test -p <package> <filter>`, confirming non-zero counts) and one `cargo clippy -p <packages> --all-targets -- -D warnings`. Before landing a milestone, also run every suite whose code path it touches, not only filters named after the feature: at least `brokk-mj-transcript projection::`, `brokk-mj-controller controller::checkpoint`, `brokk-mj-store` (whole `--lib`), `brokk-mj-daemon` (whole `--lib`), `brokk-mj-worker-runtime relay::` and `worker_runtime::`, `brokk-mj-worker --test mailbox_hook`, and `node --test scripts/release-workflow.test.mjs` when build inputs change. Gate every new Unix-only helper with `#[cfg(unix)]` (the Windows lane runs clippy with `-D warnings`), and dispatch `nightly.yml` after the push. The relay protocol change needs `cargo test -p brokk-mj-core relay::protocol`. Wire or session-detail changes need the web unit suite and the deterministic Playwright suite (`tests/e2e/web`). End-to-end runs use `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID target/debug/mj --instance live-ckpt …` and finish with `… daemon stop`, verifying that the PID exited.


## Validation and Acceptance

Milestone 1, with real Git and a running writer:
- Live capture never changes refs, the index or the worktree.
- It restores HEAD, refs, stash entries and tracked edits.
- If HEAD moves mid-capture, the refs are kept and only the working state is dropped.
- An in-progress rebase is recorded without being aborted.

Milestone 2:
- A turn's sync transfers and writes about the turn's new bytes. Measure wire bytes, daemon bytes written and wall time on a session holding a 400 MiB native file.
- Overlapping triggers produce one rerun, never two concurrent syncs.
- A crash mid-sync never changes the published row.
- Old workers are never asked to sync.

Milestone 3, using Prototype A's integrated test extended to the three steps:
- A Running user turn with an open stream and a pending tool restores as an explicit interruption.
- Native-use evidence is Unknown when F > S.
- Mail accepted in (S, F] is delivered exactly once after restore.
- With the container confirmed absent, Resume onto local continues the native conversation, and the committed and uncommitted work is present.
- A legacy-archive session still resumes.

Milestone 4:
- Suspend finishes without packing an archive, and resume continues.
- An old-worker session suspends after a worker upgrade.
- Removed and AWS-terminated hosts classify as gone, and a configured-but-unreachable host stays Unknown.
- The breaking-migration upgrade test passes with isolated `MJ_CONFIG_DIR` and `MJ_DATA_DIR`.

Milestone 5:
- With defaults, the bucket is created once.
- The keep directory reaches S3 only through presigned URLs, and no instance role exists.
- A replacement instance pulls before pushing.
- Suspend and destroy delete the prefix through the daemon.

Milestone 6: the scenarios in Purpose pass.


## Idempotence and Recovery

A generation is published only when its row commits after the daemon's fsync. A crash mid-sync leaves an unreferenced build directory, which the sweep removes when it has no live writer. Restore and destroy cancel and await an in-flight sync through the session actor. Default-bucket creation is idempotent and tagged. Worker sync staging is cleared on `ReleaseSync` and at worker start. Re-offering mail is safe, because the worker dedupes on delivered keys.


## Artifacts and Notes

Prototype A: commit fcc467d9d (`live_ckpt_seed`), report `.mj/agents/567dd39ffb489c2b0205e7ec46b54fa3/seed-prototype.md`. Prototype B: `findings.md` under `.mj/agents/694b966e1bdcd30cb5a1d60c9feb3293/`.

Large-file measurement (`cargo test -p brokk-mj-session-runtime live_sync_measure_large -- --ignored --nocapture`, harness 7cdb074ef):

    AppendLog 400.7 MiB, 50 KiB appends: payload 52,024 B; bulk socket 71,969 B; materializer writes 104,048 B; prepare about 140 ms
    SQLite 494 MiB, 32 KiB pages, about 1 MiB of inserts plus updates per sync: payload 1.2-1.4 MiB; bulk socket 2.7-2.9 MB
      before direct capture: worker reads about 1.04 GB, prepare 1.8-3.0 s (whole-DB backup written to staging, then re-read)
      after direct capture (c6cf1a716, `sqlite_dbpage` in one read transaction): worker reads about 520 MB, prepare 0.56-0.66 s

The remaining SQLite cost is one sequential read of the database per sync. Using the WAL as a hint for changed pages could reduce it later, if it ever matters.

## Interfaces and Dependencies

Relay (`mj-core/src/relay/protocol.rs`), gated on a new protocol constant (Milestone 2b commits 6d99b60f1 and f61d163a7):
- `PrepareSync { known: Vec<KnownFile> }`. Each `KnownFile` carries its path, its `SyncType`, and what the daemon holds: the synced length, inode and `tail_sha256` (the 64 KiB window) for append types; the sha256 for WholeFile; the page size, count and page hashes for SqlitePages.
- The answer lists a `SyncFile` per selected item, with its `SyncType` and one of `Unchanged | Append { from, to, range_sha256 } | Whole { len, sha256 } | Pages { page_size, page_count, changed }`, plus the staged extras: the five worker fields with ordinal S, the Git capture, and launch state.
- `ReadSyncRange { file, offset, len }`, on the bulk connection.
- `ReleaseSync`.
- A ref-change report.

Materializer (Milestone 2d): `materialize_generation(mirror_session_dir, published, answer, source) -> BuiltGeneration { build_dir, manifest, unreferenced }` and `known_files(published) -> Vec<KnownFile>`, the single derivation of what the daemon holds.

Store (`mj-store/src/database/session_mirrors.rs`): `publish_generation(session_id, generation, capture_ordinal, build_dir, manifest_json) -> Result<PublishOutcome>`, where `PublishOutcome` is `Published { replaced_build_dir: Option<String> }` or `Stale`. Also `load_published_generation(session_id)`, `referenced_build_dirs()`, the mirror path helper and the reserved `live/` name. Every transition to Lost that consults "has a checkpoint" must also consult this table.

Daemon (`mj-session-runtime` and `mj-daemon`): the sync work inside the session actor's task, the mirror layout and publication, and the presign endpoint for keep.

Controller (`mj-controller`): restore-source selection between a legacy archive and a mirror generation, the three restore-time steps, and the EC2 AWS-terminated classification.

Checkpoint (`mj-checkpoint`): live capture mode in `snapshot.rs`, and restore of native files and launch state from a mirror generation through `restore.rs`.

No new external dependencies, unless the measurement selects rsync. The worker uses HTTP PUT and GET against presigned URLs through an existing HTTP client crate already in the workspace; verify which one is used before choosing.

Revision note (2026-12-03, advisor review and Prototype A): rewrote the plan around seed restore with three restore-time steps; made the store row the publication point and the session actor the sync owner; made the Git part inheritance explicit; split the migration into compatible and breaking steps; made append-offset the provisional transfer, with rsync conditional; replaced the S3 instance role with daemon-presigned URLs; brought AWS-terminated classification into scope. Earlier drafts are in git history (commits a56d57cba through eacdb95dc).

Revision note (2026-12-03, old workers): reworded the old-worker step to say it reuses today's suspend-time upgrade, after the user asked why it is needed.

Revision note (2026-12-03, SQLite): Antigravity databases reach 500 MB, so SQLite stores move by page delta; recorded Milestone 1 and Codex's Prototype B result.

Revision note (2026-12-03, sync types): settled the transfer as mj's own engine keyed by sync type, after Prototype B's measurements; the rsync decisions no longer apply.

Revision note (2026-12-03, Prototype B final): recorded the final per-harness results and measurements; kept the prototypes on master.

Revision note (2026-12-03, selector): the native selection is per-harness code with security passes, not a pattern table; sync types attach to its output items (raised by the worker slice).

Revision note (2026-12-03, interfaces): updated Interfaces to the implemented protocol, store and materializer shapes.

Revision note (2026-12-03, hashing): append checks use inode plus a 64 KiB tail window on the worker and chunk hashes on the daemon, so no sync reads a whole log.

Revision note (2026-12-03, Codex goal): Codex goal state syncs as the existing per-thread JSON (WholeFile), not as a SQLite page delta (raised by the handlers slice).

Revision note (2026-12-03, SQLite layers): SQLite mirrors are an immutable base plus page-patch layers with compaction, replacing copy-on-write copies (raised by the daemon slice).

Revision note (2026-12-03, mirror paths): recorded the `native/` mirror prefix and corrected the launch record (a capture-time file honored by live capture, not synced).

Revision note (2026-12-03, Milestone 2): recorded Milestone 2's landing and validation.

Revision note (2026-12-03, no marker): mirror restores settle all in-flight state so existing archive validation passes unchanged, avoiding an archive schema bump (raised by the transient-archive slice).

Revision note (2026-12-03, mail re-offer): re-offer is restricted to rows accepted after S, because the worker's delivered-key retention is capped at 512 (raised by the integration slice).

Revision note (2026-12-03, spot): recorded that Spot instance support exists upstream; local master must merge origin/master before pushing.

Revision note (2026-12-04): recorded the post-landing CI breakage and its fix in Progress and Surprises, and widened the pre-landing suite list in Concrete Steps, because filters named after the feature missed regressions in neighbouring suites that share its code paths.

Revision note (2026-12-04, Milestone 4 structure): recorded the slice structure, the final-sync contract, the unchanged upgrade position, what retirement keeps, the sealed-generation notice rule, the AWS query scope and the shared mirror-to-archive function, from the switchover reconnaissance and implementer findings.
