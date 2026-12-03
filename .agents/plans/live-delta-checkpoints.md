# Live, delta-synced checkpoints: one mechanism, no quiescing, restore as crash recovery

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

Mjolnir (the `mj` command) runs coding agents in sessions. Each session runs on a target: the local machine, a Podman container, or a remote host reached over SSH (including EC2 hosts). The daemon (`mj daemon-run`, the control plane that owns the database) keeps each session's record and transcript. The worker (`mj-worker`, one process per session, running on the target) runs the agent's harness (Claude Code, Codex, and others) and owns the session's Git checkout and its relay journal, an append-only log of everything that happened in the session.

Today a session's work is saved only when it is suspended. Suspend stops the agent's processes, freezes the relay so that the worker's state and the daemon's transcript match exactly, packs a full checkpoint archive (Git delta, full transcript, the harness's native session files, worker state), and downloads all of it. Taking that copy is expensive and pauses the agent, so it happens once. If a target's disk is lost while a session runs, everything since the last suspend is gone.

After this change, the daemon keeps an up-to-date copy of every running session, called the session mirror, and refreshes it without pausing the agent. Our own session log already streams to the daemon, so the daemon appends it to the mirror as events arrive. The harness's native session files and the Git state are synced as deltas at the end of every turn, after every commit (commits usually happen mid-turn), and at suspend. Each sync sends roughly the bytes the session produced since the previous one. A checkpoint is simply a published generation of the mirror. Restoring one (Resume on another target, Move, or recovery after a target is lost) puts the mirrored files on the destination and starts the worker, which recovers exactly as it would after an unclean machine shutdown. Suspend becomes "stop the processes, final sync, tear down". There is one checkpoint mechanism, with no separate snapshot path.

The end goal, stated by the user, is to run sessions safely on EC2 spot instances, which AWS can reclaim with about two minutes' warning. For that, a session's keep directory (`.mj/keep`, exported to agents as `MJ_KEEP_DIR`, for scratch evidence and results; it can be large) must survive the instance as well. The keep directory does not belong in the daemon's mirror. On EC2 targets, the instance pushes it to S3, and a replacement instance pulls it from there. Checkpoints stay in one place, the daemon's mirror, and S3 holds only keep data.

The premise, ruled by the user: agents and harnesses demonstrably recover from an unclean machine shutdown, so they can tolerate a checkpoint that was copied while they kept running.

To see it working, in an isolated test instance named `live-ckpt`:

1. Start a session on a Podman container target in a managed clone of a repository with a reachable origin.
2. Ask the agent to edit a file, commit it, then edit another file without committing, in one turn.
3. While the turn runs, watch the daemon log record a sync after the commit and another at turn end. Each sync reports only kilobytes transferred, not the size of the transcript.
4. Remove the container and its volumes out of band, so that the target is confirmed absent.
5. Run `mj --instance live-ckpt resume --session <id> --target local`. The session continues the same native conversation: the agent remembers the turn. `git log` shows the commit, and `git diff` shows the uncommitted edit.
6. Suspend a second session: it takes seconds, and the final sync is small.


## Progress

- [x] (2026-12-03) User direction recorded: one common checkpoint mechanism, captured without quiescing, transferring deltas of our session log and the native log. The earlier commit-snapshot design is shelved on local branch `commit-snapshots` (22 commits).
- [x] (2026-12-03) Reconnaissance: quiescence dependencies, checkpoint bytes and transfer options, crash recovery as the restore model, and whether relay state is a fold of streamed journal events. Reports are in `.mj/agents/` (untracked).
- [x] (2026-12-03) User decisions: rsync for native files, unless every harness's latest version is append-only, in which case our own append-offset sync is acceptable (possibly after upgrading the Grok pin); sync at turn end, at mid-turn commits and at suspend.
- [x] (2026-12-03) Per-harness native write patterns checked from source; not conclusive.
- [ ] Measure per-harness change classes and bytes per turn (Prototype B) and decide between append-offset and rsync.
- [ ] Milestone 0, prototypes: a journal rebuilt from streamed events recovers a worker; per-harness tolerance of a live-copied native session, plus change classes and bytes per turn.
- [ ] Milestone 1: live Git capture.
- [ ] Milestone 2: the session mirror, the worker's sync staging, host rsync transport and triggers.
- [ ] Milestone 3: restore from the mirror as crash recovery (Resume and Move).
- [ ] Milestone 4: suspend and Move switch to the mirror; legacy archives stay restorable; the old live-incompatible capture path is removed; removed hosts count as gone.
- [ ] Milestone 5: keep directory to S3 on EC2 targets (managed default bucket and instance role, overrides), and the spot interruption trigger.
- [ ] Milestone 6: end-to-end scenario, including a simulated spot interruption.


## Surprises & Discoveries

- Observation: restore can reuse crash recovery almost directly. The worker's journal recovery truncates its own incomplete final record and rejects gaps, digest conflicts and a snapshot ahead of the journal. Recovery interrupts in-flight commands without replaying them. The transcript projection settles tools and streams on `SessionRestarted`. The harness reopens its native session through ACP resume or load.
  Evidence: `mj-worker/src/relay/journal.rs` around lines 92–185 and 553–566, and 1447–1580; `mj-transcript/src/projection/observation.rs` around lines 582–680 and 891–933; `mj-worker/src/relay.rs` around lines 2164–2222; `mj-worker/src/acp/session.rs` around lines 537–650.

- Observation: most of what quiescence buys today is either teardown (stopping processes, the untracked-file consent, aborting a merge or rebase, sealing the relay) or a guarantee stronger than crash consistency (the relay barrier that freezes dispatch so worker state, daemon projection and native files match exactly). The real hazards for a live capture are narrower:
  - Git state read at different moments.
  - Worker-owned state, which must be read together with its journal position.
  - SQLite native stores, which need the existing online backup.
  - Native files that are rewritten in place instead of appended.
  Evidence: quiescence reconnaissance; `mj-controller/src/controller/lifecycle.rs` around lines 1317 and 1383; `mj-checkpoint/src/checkpoint/capture.rs` around line 926; `mj-checkpoint/src/snapshot.rs` around lines 1154–1207 and 2374–2510; `mj-worker/src/relay/checkpoint_hold.rs`; `mj-controller/src/controller/checkpoint/latched.rs` around lines 618–807.

- Observation: the relay event pages the daemon receives are the contiguous journal records, with ordinals and digests, as typed values rather than the original bytes. But the worker's durable state is not a pure fold of the journal. The relay snapshot also holds state persisted without a journal event (native-use evidence, a parked Move prompt context, the ledger marker, an in-place move hold). Recovery reads the snapshot and then folds only the later journal tail. Garbage collection records the retained frontier in the snapshot before deleting acknowledged segments.
  Evidence: `mj-worker/src/relay/replay.rs` around lines 389–443; `mj-worker/src/relay.rs` around lines 961–965, 1218–1249 and 2227–2249; `mj-worker/src/relay/commands.rs` around lines 67–132 and 700–730; `mj-worker/src/relay/journal.rs` around lines 190–205 and 1235–1255; `mj-core/src/relay/snapshot/digest.rs` around lines 13–34.

- Observation: the worker can acknowledge a journaled command before the daemon has received the matching event, so a target lost between the two loses that event even though the client saw success. This is inherent to any asynchronous copy, as it is to a crash.
  Evidence: `mj-worker/src/relay/commands.rs` around lines 1932–1962; `mj-session-runtime/src/session_manager/standalone.rs` around lines 988–1002.

- Observation: checkpoint archives from the last seven days on this host are 22.8 MiB at the median, 39.5 at p90, 74.7 at p99 and 188.7 at most. Individual native files reach 510 MiB (Claude JSONL) and 429 MiB (Codex rollout). Active relay segments stay under 1 MiB, because the journal seals gzip segments.
  Evidence: bytes-and-transfer reconnaissance (`du` on this host; remote and container roots excluded).

- Observation: rsync is present on this host and in the daemon image, but not established on every target. An unused installer exists (`mj-targets/src/targets/bootstrap.rs` around lines 409–419). macOS ships openrsync, whose interoperability is unverified.
  Evidence: bytes-and-transfer reconnaissance.


- Observation: not every harness only appends to its native session files:
  - Grok's public source atomically replaces a potentially large `chat_history.jsonl`. That source predates the current 1.0.100 binary, so the latest behavior is unproven.
  - OpenCode (`opencode.db`) and Antigravity use SQLite and need the existing online backup.
  - DSH appends, but truncates on failed writes and during crash repair.
  - Claude and Antigravity capture arbitrary files under their session subtrees.
  Pinned and latest versions: Claude 2.1.326 and 2.1.336, Codex 0.170.0 and 0.173.0, Grok 1.0.89 and 1.0.100, Kimi 2.6.3 and 2.9.0, OpenCode 2.2.7 and 2.4.4, DSH bridge 0.8.2 (runtime 0.2.2-rc.5), Antigravity 1.5.16 and 1.5.23, Muse 1.4.25-R9361.1 (latest unknown). MiniMax mcode has no pin yet.
  Evidence: per-harness reconnaissance, `.mj/agents/a47b44d81ba72c740cc432508df48de1/native-investigation.md`; `mj-checkpoint/src/checkpoint/native_scan.rs` around lines 548–563, 588–667, 812–891.

- Observation: MiniMax mcode 0.8.2 keeps history in `$MINIMAX_DATA_DIR/v2/sessions/YYYY/MM/DD/<time>-session_<id>/messages.jsonl` (with `manifest.json`, `snapshots/` and `reports/`), metadata in `v2/sqlite/runtime-state.sqlite` (WAL), and per-session extras in `sessions/<mvs_id>/`. Normal turns append, but compaction, rewind and turn settlement replace `messages.jsonl` atomically. Strict reads reject a truncated last line. mcode has its own repair path, but whether ACP resume triggers it is unverified.
  Evidence: notes from the mcode integration session, `/home/jonathan/Projects/mjolnir/.mj/clones/da74a447b3f711f32a8528539f953714/.mj/agents/5f1e72a225e9b8aa9d7b8352914bb7d7/session-storage.md`.

## Decision Log

- Decision: one checkpoint mechanism. A checkpoint is a published generation of the daemon's session mirror. Suspend, Move, Resume, recovery after target loss and bundle export all use it. No separate snapshot path exists.
  Rationale: user direction. The shelved commit-snapshot design kept finding overlap and ordering bugs between two kinds of saved state.
  Date/Author: 2026-12-03, user.

- Decision: capture does not quiesce. Stopping processes, the untracked-file consent, aborting a merge or rebase, and sealing the relay belong to suspend's teardown, not to capture. A live capture is allowed to be crash-consistent per file, not a point-in-time image of the whole machine.
  Rationale: user direction. Agents and harnesses recover from unclean shutdowns. The quiescence reconnaissance shows that those steps exist for teardown or for a guarantee stronger than crash consistency.
  Date/Author: 2026-12-03, user.

- Decision: restore is crash recovery on a new machine. The destination gets the mirrored worker relay state (snapshot plus journal), the native session files, launch state and the Git checkout. The worker then starts through its ordinary `DurableRelay` open and recovery, `SessionRestarted` settlement and ACP native load. Archive checks that exist only because checkpoints used to be quiesced (Idle execution, no streaming items, an exact frontier match) do not apply to mirror restores. Invariants that recovery itself enforces (journal chain and digests, identity, attachments, paths, a single writer) stay.
  Rationale: crash-recovery reconnaissance. Reusing the recovery path the system already depends on avoids a second settle path.
  Date/Author: 2026-12-03, plan author.

- Decision: our session log is mirrored from the event stream the daemon already receives. The daemon appends each applied relay event, in journal format, to the mirror's journal as part of applying the page. The worker contributes only its relay snapshot file at each sync, written by the worker itself under its own relay lock, which does not pause the agent. Restore installs that snapshot plus the mirrored journal from the snapshot's ordinal onward.
  Rationale: the journal is already transported live, so re-sending it would duplicate traffic. Snapshot-only state (native-use evidence and the like) needs the worker's own snapshot. State changed only in the snapshot after the last sync is lost on target loss, as in a crash. Milestone 0 must prove that typed events re-serialize to journal records that recovery accepts.
  Date/Author: 2026-12-03, plan author (after verification).

- Decision: sync runs at the end of every turn, after every commit (usually mid-turn), and at suspend. The worker detects commits by checking the ref state after each completed tool call; that check is a cheap `git for-each-ref` plus HEAD read. Syncs for a session are serialized by one daemon-owned task with a rerun flag, so triggers that arrive during a sync coalesce into one follow-up.
  Rationale: user ruling ("turn end + commit + suspend; commits will usually be mid-turn"). Agents commit through tool calls, so a post-tool-call ref check catches commits without filesystem watching.
  Date/Author: 2026-12-03, user and plan author.

- Decision (2026-12-03, reopens the transfer choice; supersedes the two rsync decisions below until measured): the transfer method is provisional. The evidence for rsync was weaker than recorded: Grok's atomic replace comes from public source older than the current binary; mcode's per-turn replacement frequency is unmeasured; DSH truncates only on a failed write or a crash repair; SQLite stores need an online backup either way; Claude's and Codex's write patterns are unverified. rsync also reads every large file in full on both ends at each sync to compute block checksums. The default candidate is "ship what's appended": the worker sends bytes past the last synced offset after confirming that a hash of the previously synced prefix (or of its tail) is unchanged, and sends the whole file when the file was replaced (new inode), truncated or rewritten. This is correct for every observed pattern and reads only new bytes. rsync is chosen only if Prototype B's measurement shows large native files replaced or rewritten every turn.
  Rationale: the user asked whether rsync's necessity was validated, and it was not.
  Date/Author: 2026-12-03, user and plan author.

- Decision (conditional; applies only if the measurement selects rsync): rsync reaches session containers through mise, the same mechanism that already installs project tools. mj layers in a small mise config of its own through mise's global-config path, which mj does not use yet, containing `[bootstrap.packages] "apt:rsync"`. `mj image build` then bakes rsync into every image it builds, and the post-clone "Install project tools" step (`mj-worker/src/worker_runtime/project_tools.rs`, which runs `mise bootstrap packages apply --yes` and `mise install`) installs it inside containers whose image lacks it, the default `buildpack-deps:noble` image included. EC2 sessions run in containers from these images, so EC2 hosts need nothing. On bare SSH hosts and the daemon's host, mj installs nothing: `mj doctor` and a session notice report a missing rsync. The unused `install_rsync_plan` in `mj-targets/src/targets/bootstrap.rs` is not revived; Milestone 4 deletes it.
  Rationale: user ruling ("that's the right design if we do need rsync"). rsync is mj's requirement, not the repository's, so it doesn't belong in each project's recipe. Using mise keeps one mechanism for both image builds and live installs, and nothing is installed on hosts the user owns.
  Date/Author: 2026-12-03, user and plan author.

- Decision (supersedes the managed rsync binary): native files, the worker's relay snapshot and generated artifacts (SQLite backups, the Git delta) are transferred with rsync, and the host provides rsync. Each target uses its system rsync, and so does the daemon's host. mj supplies it where mj builds the environment:
  - **Images:** the session images that `mj image build` produces bake rsync in.
  - **SSH and EC2 hosts:** bootstrap installs it with the existing `install_rsync_plan` (`mj-targets/src/targets/bootstrap.rs` around lines 409–419) as part of host setup.
  - **The daemon image:** `containers/Containerfile.daemon` already includes it.
  The daemon runs the rsync client, and the target side runs `rsync --server` through the session's existing exec transport via an `--rsh` wrapper. Reuse the wrapper style legacy Move used: `open_ssh_session_without_marker` in `mj-core/src/targets.rs` around lines 469–480 exists for exactly this. Each new mirror generation is built with `--link-dest` against the previous one.
  When a target has no usable rsync (for example a third-party image mj didn't build), live checkpoints fail visibly for that session: a notice at session start names the missing binary and the fix (rebuild the image with `mj image build`, or install rsync), and the session keeps running. Suspend then offers `--without-checkpoint`, as it does for any checkpoint failure.
  Rationale: the user ruled that rsync should be host-provided and part of what mj image build bakes in, rather than a binary mj ships. The harness check ruled out append-offset (Grok atomic replace, SQLite stores, DSH truncation). Supported options are limited to those both GNU rsync 3.x and macOS's openrsync accept, since a daemon on a Mac runs openrsync as the client; Milestone 2 verifies interoperability against a Linux GNU rsync server.
  Date/Author: 2026-12-03, user and plan author.


- Decision: on EC2 targets, the keep directory is synced to S3 by the instance itself, not by the daemon. It is pushed at the same triggers as the checkpoint sync, and a replacement or restore destination pulls it. Sync is file-granular ("upload what changed", as `aws s3 sync` does), because keep files are mostly written once. Keep data is not versioned with checkpoint generations: restore takes the latest. Checkpoints stay solely in the daemon's mirror.
  Rationale: user direction ("leave chkpt syncing to daemon, but add a field for s3 bucket where we push .keep"). Keep data can be large and is needed only by the next instance. Sending it in-region from the instance avoids the daemon's link and keeps checkpoint ownership in one place.
  Date/Author: 2026-12-03, user and plan author.

- Decision: credentials come from an EC2 instance profile, never from static keys copied to the instance. By default, `mj ec2` idempotently creates one clearly named, mj-tagged role and instance profile (for example `mj-ec2-instance`). Its policy is least-privilege: list, get, put and delete on the keep bucket and prefix only. It is created only when keep sync is enabled. Override: `instance_profile = "<existing name>"` on the EC2 target uses an organization-provided profile, and mj creates nothing.
  Rationale: the user asked whether creating roles is standard practice for a tool that uses EC2. It is AWS's recommended credential mechanism for instances, and comparable tools create their own instance roles (SkyPilot's `skypilot-v1`, Ray's `ray-autoscaler-v1`, EKS node-group and Batch instance roles). The override covers organizations that forbid `iam:CreateRole` or `iam:PassRole`.
  Date/Author: 2026-12-03, user and plan author.

- Decision: the default works with no configuration. On first use, mj creates one bucket per AWS account and region, named `mj-keep-<account-id>-<region>`: public access blocked, default encryption on, a lifecycle rule that aborts incomplete multipart uploads, and versioning off. The layout is one prefix per session, deleted when the session is destroyed or suspended. Suspend is the existing point at which the keep directory disappears, so a suspended session resumes without it, as today. The S3 copy exists to carry the keep directory across loss or replacement of a running instance (a spot interruption, a lost host) and across Move. Overrides on the EC2 target: `keep_bucket = "s3://bucket/prefix"` uses the user's own bucket; `keep_bucket = "off"` disables keep sync, so the keep directory travels only on Move, as today.
  Rationale: user ruling: "a reasonable default for almost everyone, can override if necessary". Account and region make the name globally unique, and same-region placement avoids transfer charges.
  Date/Author: 2026-12-03, user and plan author.

- Decision: the worker on an EC2 spot instance watches the instance-metadata interruption notice and, on notice, runs an immediate final sync: the checkpoint to the daemon and the keep directory to S3. Detecting a terminated instance through the AWS API, as definitive evidence that the target is gone, and replacing the instance automatically, are recorded as follow-ups, not part of this plan.
  Rationale: about two minutes of warning is usually enough for a delta sync, which turns most interruptions into a clean save. The user scoped automatic failover out earlier.
  Date/Author: 2026-12-03, plan author.

- Decision: restore trims every restored JSONL native file to its last complete, newline-terminated record before starting the harness, the same rule the worker's own journal recovery applies. A live copy of an append-only file can end mid-line, and at least one harness (mcode) rejects a truncated last line. Prototype B confirms per harness whether the trim is needed and sufficient.
  Rationale: this is the generic crash-recovery step for append-only logs, applied once at the restore boundary instead of relying on each harness's own repair.
  Date/Author: 2026-12-03, plan author.

## Outcomes & Retrospective

Not started.


## Context and Orientation

Terms used in this plan.

A target is where a session runs (`mj-targets`, `mj-core/src/targets.rs`): local, Podman container, or SSH (bare hosts and EC2 hosts created by `mj ec2`, `mj-cli/src/ec2.rs`). The worker root is the per-session directory on the target where the worker keeps its files, including the relay. The harness home is the per-session directory where the harness keeps its native session files. Each harness's native file selection is defined in `mj-core/src/config/harness.rs` (around lines 1435–1445) and `mj-checkpoint/src/checkpoint/native_scan.rs`. SQLite stores are copied with SQLite's online backup there (around lines 812–867), and credentials are excluded by selection.

Relay and journal: the worker records every session event in an append-only journal. The active file is JSONL, and older segments are sealed as gzip and pruned once acknowledged (`mj-worker/src/relay/journal.rs`). It also keeps a relay snapshot, which recovery reads before folding the later journal tail (`mj-worker/src/relay.rs` around lines 961–965 and 1218–1249). The daemon receives the journal as ordered event pages (`mj-worker/src/relay/replay.rs` around lines 389–443) and applies them to its projection in `StandaloneSession::apply_event_page` (`mj-session-runtime/src/session_manager/standalone.rs` around lines 810–822 and 1107–1141). A turn's end is visible there as a newly projected `HarnessTurnSettled` or `CommandCompleted { outcome: Prompt { .. } }`, the predicate the project-memory sync trigger already uses.

Crash recovery: on start, the worker opens its relay (`DurableRelay`). Opening truncates an incomplete final journal record, folds the tail after the snapshot, and interrupts in-flight commands. The projection then settles them on `SessionRestarted` (`mj-transcript/src/projection/observation.rs` around lines 891–933), and the harness reopens its native session through ACP resume or load (`mj-worker/src/acp/session.rs` around lines 537–650).

Today's checkpoint: `suspend_session_controlled_with_manager` in `mj-controller/src/controller/lifecycle.rs` stops borrowed children and the worker's processes. The latched checkpoint in `mj-controller/src/controller/checkpoint/latched.rs` freezes dispatch with a relay barrier and builds an archive (`mj-checkpoint/src/checkpoint/capture.rs`): an origin-relative Git delta (`mj-checkpoint/src/snapshot.rs`), the canonical session from the daemon's projection plus worker-owned state, native files, attachments, reports, project memory and the Codex goal database (`mj-worker/src/checkpoint/codex_goal.rs`). The archive is then downloaded and installed. Resume restores archives in `mj-controller/src/controller/resume.rs` and `mj-checkpoint/src/checkpoint/restore.rs`.

Store: SQLite through `mj-store`; migrations live in `mj-store/src/database/schema.rs`, and the revision constant is in `mj-store/src/database.rs`.

Shelved work worth reusing, on local branch `commit-snapshots`:
- the serialized per-owner sync coordinator with coalescing and the shared turn-settled predicate (`mj-daemon/src/daemon/commit_snapshot.rs` and `mj-session-runtime` changes in commit 505ea7067)
- the live, non-mutating Git capture with ls-remote exclusions, tracked-only stash rebuild and `CaptureGit` (commits a894fe2b8 and 31d6fa7d4)
- interrupted-turn settlement through projection transitions (8632213cf)
- the removed-host classification (0db5f4e78)
Read them for technique; don't cherry-pick wholesale, since their storage model is superseded.


## Plan of Work

Milestone 0, prototypes (de-risking; each has a promote-or-discard criterion).

Prototype A, the journal from the stream. In `mj-worker` tests, drive a relay through a recorded session, including mailbox acceptance, a hook lease and a command ledger entry. Collect the event pages exactly as `replay.rs` serves them. Re-serialize them with the journal writer into a fresh worker root, together with a relay snapshot the worker wrote at an earlier ordinal, and open `DurableRelay` on the result. Promote if the recovered state equals the original's at the same ordinal and attach passes its ordinal and digest checks. If typed events don't round-trip byte-compatibly, change the plan so that the mirror journal is synced by rsync from the worker's journal files instead, which are append-only and sealed segments, so rsync handles them well.

Prototype B, per-harness tolerance of a live copy. Add `tests/e2e/live_checkpoint_native_copy.py`, in the style of `tests/e2e/claude_stripped_credentials.py`. For each harness with a login available on the test host, it starts a session in an isolated instance, copies the selected native files mid-turn (SQLite through online backup), kills the harness and worker, puts the copy in place, restarts, and checks that the conversation resumes through ACP load. Record per harness: tolerated, tolerated after the copy order is fixed, or needs special handling. Harnesses that fail get a handling decision in the Decision Log before Milestone 3.

Milestone 1, live Git capture. In `mj-checkpoint/src/snapshot.rs`, add a live capture mode of the origin-delta capture that never stops processes, never asks for consent and never aborts anything:
- **Runner:** wrap the runner in `CaptureGit`, which disables gc, maintenance and optional locks.
- **One cut:** pin refs once, then capture tracked working state through the existing private-index stash-create path, which leaves the real index untouched.
- **Consistency check:** after capture, verify that HEAD and the pinned refs are unchanged. If they changed, or a lock was held, this sync skips the Git part and reports it. The next trigger tries again, so there is no retry loop.
- **Operation in progress:** record HEAD and refs only, with a notice.
- **Never saved:** untracked files.
- **Exclusions:** computed with ls-remote and no fetch, falling back to the existing `origin_exclusions` policy with a stale notice.
- **Stash entries:** rebuilt as tracked-only commits.
Suspend keeps its untracked-file warning and abort consent as teardown steps, run before its final sync.

Milestone 2, the session mirror and sync. The daemon owns one mirror per session under its data directory, `session-mirrors/<session-id>/`:
- `journal/`: appended by the daemon itself.
- `generations/<n>/`: each holds `relay/snapshot`, `native/<harness-home-relative paths>`, `launch/` (the launch record, the Codex goal database backup, attachments, reports, project memory) and `git/` (the metadata JSON and pack), plus `manifest.json`.
- `current`: a pointer file replaced atomically when a generation is published.
- **Publishing a generation, which is what a checkpoint now is:** rsync into `generations/<n+1>` with `--link-dest=../<n>`, verify, write `manifest.json` (file list with sizes and hashes, the snapshot's relay ordinal, the Git notices, the trigger), fsync, then replace `current`.
- **Retention:** the current generation and the previous one. Journal records older than the oldest retained generation's snapshot ordinal are pruned.

Journal mirroring (if Prototype A is promoted): in `apply_event_page`, append the page's records in journal format to the mirror journal and flush them before persisting the daemon's frontier, so the mirror journal is never behind the projection.

Worker sync staging: a new relay request, `PrepareSync`, is handled off the relay lock, like deferred Attach. The worker writes into `<worker root>/sync-staging/` a fresh relay snapshot (taken under its own relay lock, without pausing dispatch), SQLite online backups of the selected native databases, the Codex goal database backup, launch-state copies, and the live Git capture (the latter only when the session owns its checkout; borrowed children skip Git). It returns a file list: staging-relative paths plus harness-home-relative paths of the selected append-only and replaced native files, which rsync reads live. After publishing, the daemon sends `ReleaseSync`, and the worker clears the staging directory.

Transport: the host's rsync (Decision Log). Add rsync to the packages `mj image build` bakes into session images (see `mj-cli/src/image_commands.rs` and the image definitions it builds), and run `install_rsync_plan` during SSH and EC2 host bootstrap. Add an `mj internal-rsh` helper that the rsync client runs as `--rsh`. Given the session, it opens the same exec transport that worker commands use, running `rsync --server` on the target: a local process, `podman exec -i`, or SSH through `open_ssh_session_without_marker` with mj's multiplexed connection. At session start, the worker checks for rsync and reports its absence as a visible notice. Verify a macOS openrsync client against a Linux GNU rsync server with the exact option set used.

Triggers: one daemon-owned task per session serializes syncs, holds no upgrade admission (it's restartable), and coalesces triggers that arrive during a sync into one rerun. It fires on:
- **Turn end:** the shared turn-settled predicate.
- **Commit:** the worker checks HEAD and refs after each completed tool call and reports a change. The report is protocol-gated, so older daemons never see it.
- **Worker attach.**
- **Suspend:** the final sync.
- **The spot interruption notice** (Milestone 5).
Relay protocol: the next version after the current one adds `PrepareSync` and `ReleaseSync` plus the ref-change report, gated so that older workers are never asked.

Milestone 3, restore from the mirror as crash recovery. When Resume, Move or recovery restores a session whose latest checkpoint is a mirror generation:
- **Provision:** set up the destination as today.
- **Push the files:** rsync the generation's relay snapshot plus the mirror journal tail from the snapshot's ordinal into the destination worker root, the native files into the harness home, and the launch state into place. Then trim each restored JSONL native file to its last complete line (Decision Log).
- **Git:** restore the checkout with the existing `restore_workspace_snapshot`, which clones origin and applies the delta, working state included.
- **Start:** start the worker, which opens its relay through ordinary recovery. The daemon reattaches; because the mirror journal is never behind the projection, the frontiers agree.
- **Conversation:** same harness and profile continues the native conversation. A cross-harness or cross-profile Move keeps today's canonical handoff summary.
- **What doesn't apply:** archive checks that existed because checkpoints used to be quiesced (Idle execution, no streaming items). In-flight work is settled by recovery's own `SessionRestarted` handling.
- **Legacy archives:** sessions whose latest checkpoint is a legacy archive keep the existing restore path unchanged.

Milestone 4, switch over:
- **Suspend:** stop processes as today, run the teardown consents, close the relay, run the final sync (exact, since everything has stopped), record the generation as the session's checkpoint, then tear down. No archive is packed.
- **Move:** sync the source, then restore the generation on the destination.
- **Bundle export:** reads the mirror.
- **Removed:** the quiesced capture machinery that nothing uses any more (the checkpoint relay barrier holds for capture, staging and prestage, archive packing for suspend). Keep everything legacy restore needs.
- **Removed hosts:** a host removed from mj's configuration counts as gone (port 0db5f4e78 from the shelved branch).
- **Store:** a migration adds `session_mirrors` (`session_id` as the primary key with cascade, current generation, manifest JSON last) and makes the session's checkpoint reference either a legacy archive or a mirror generation. An older daemon would treat a mirror-only session as having no checkpoint and could mark it Lost, so this is classified breaking: it raises the minimum compatible revision in the same transaction.

Milestone 5, keep directory on EC2:
- **Configuration:** add `keep_bucket` and `instance_profile` to the EC2 target configuration and `mj ec2`.
- **Default resources:** on first use, idempotently create the default bucket `mj-keep-<account-id>-<region>` (public access blocked, default encryption, an abort-incomplete-multipart lifecycle rule, versioning off), and the `mj-ec2-instance` role and instance profile with a policy limited to that bucket and prefix. Attach the profile to launched instances.
- **Sync:** at each sync trigger, the worker runs `aws s3 sync <keep dir> s3://<bucket>/<prefix>/<session-id>/ --delete` using the instance profile's credentials. Install AWS CLI v2 at instance bootstrap if the AMI lacks it. On restore to an EC2 target, it syncs back down.
- **Destroy and suspend:** both delete the session's prefix. Suspend deletes it after its final sync and teardown, keeping today's rule that the keep directory does not survive suspend.
- **Spot notice:** the worker polls IMDSv2 `/latest/meta-data/spot/instance-action` every 5 seconds, the interval AWS documents for interruption notices, and on a notice triggers the final sync of the checkpoint and the keep directory.
- **Overrides:** `keep_bucket = "s3://bucket/prefix"`, `keep_bucket = "off"`, and `instance_profile = "<existing>"`, which creates nothing.

Milestone 6, end-to-end. Run the Purpose scenario in the isolated instance `live-ckpt`. On an EC2 test instance, simulate an interruption notice (AWS FIS's "send spot instance interruptions" action, or a stubbed metadata endpoint) and confirm that the final sync happens and that a replacement instance restores the session and its keep directory.


## Concrete Steps

All commands run from the repository root on the dev profile, outside the sandbox. Per milestone, run that milestone's targeted tests (`cargo test -p <package> <filter>`, confirming non-zero counts) and `cargo clippy -p <packages> --all-targets -- -D warnings`. Cargo package names are prefixed `brokk-`, for example `brokk-mj-worker-runtime` for `mj-worker/`. The relay protocol change also needs `cargo test -p brokk-mj-core relay::protocol`, and the session-detail or wire changes need the web unit and deterministic Playwright suites (`tests/e2e/web`). End-to-end runs use `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID target/debug/mj --instance live-ckpt …` and finish with `… daemon stop`.


## Validation and Acceptance

Milestone 0:
- **Prototype A** passes when a journal rebuilt from served pages plus an earlier worker snapshot recovers to the same state as the original and attaches cleanly.
- **Prototype B** produces a per-harness tolerance table.

Milestone 1, with real Git and a running writer:
- Live capture never changes refs, the index or the worktree.
- It restores HEAD, refs, stash entries and tracked edits.
- If HEAD moves mid-capture, the Git part is skipped and reported.
- An in-progress rebase is recorded without being aborted.

Milestone 2:
- A turn's sync transfers about the turn's new bytes: measure with rsync's `--stats` on a session holding a large native file.
- Syncs coalesce: overlapping triggers produce one rerun, never two concurrent syncs.
- A torn sync never replaces `current`.
- The mirror journal is never behind the persisted frontier. Test this by crashing between the append and the frontier write.

Milestone 3:
- With the container confirmed absent, Resume onto local continues the native conversation.
- `git log` and `git diff` show the committed and uncommitted work.
- An interrupted turn is settled by recovery.
- A legacy-archive session still resumes.

Milestone 4:
- Suspend finishes without packing an archive, and resume continues.
- The migration upgrade test passes, and an older daemon refuses the store, as a breaking change should.

Milestone 5:
- With default settings, the bucket and role are created once, and a second run creates nothing.
- The keep directory reaches S3, and a restore brings it back.
- `keep_bucket = "off"` and `instance_profile` overrides behave as described.

Milestone 6: the scenarios in Purpose and the spot interruption pass.


## Idempotence and Recovery

Syncs are restartable: a generation is published only after it's complete and verified, and `current` moves atomically. A crash mid-sync leaves an unpublished generation directory that the next sync or a startup sweep removes. Bucket and role creation is idempotent and tagged. Sync staging on the worker is cleared on `ReleaseSync` and at worker start. The breaking migration is tested with isolated `MJ_CONFIG_DIR` and `MJ_DATA_DIR`, as AGENTS.md requires.


## Artifacts and Notes

To be filled with the Prototype B table, rsync `--stats` excerpts and the end-to-end transcripts.


## Interfaces and Dependencies

New dependencies:
- **System rsync** on targets and on the daemon host: baked into mj-built images, installed by SSH and EC2 bootstrap, already present in the daemon image.
- **AWS CLI v2 on EC2 instances.**
No new Rust crates are expected for S3, because the worker shells out to `aws`. Use the shared subprocess helpers.

Relay (`mj-core/src/relay/protocol.rs`):
- `PrepareSync`, answered with `{ staging_dir, files: Vec<SyncFile>, git: Option<GitCaptureSummary>, relay_snapshot_ordinal }`
- `ReleaseSync`
- a ref-change report
All are gated on the new protocol constant.

Store (`mj-store`): `session_mirrors` with its access functions (`publish_generation`, `load_current_generation`). The session checkpoint reference becomes an enum over a legacy archive and a mirror generation.

Daemon (`mj-daemon`): a sync coordinator module, the mirror layout and publication, and the rsync client invocation through `mj internal-rsh`.

Worker (`mj-worker`): the `PrepareSync` and `ReleaseSync` handlers, the post-tool-call ref check, the spot-notice watcher, and the keep sync to S3 on EC2.

Checkpoint (`mj-checkpoint`): the live capture mode in `snapshot.rs`, and restore from a mirror generation in `checkpoint/restore.rs`.

Revision note (2026-12-03): added the EC2 spot goal, the keep directory in S3 (managed default bucket and instance profile, overrides), and the interruption-notice trigger, at the user's direction.

Revision note (2026-12-03, transfer): the harness check ruled out append-only everywhere, so rsync was chosen as a pinned managed binary; completed Context, Plan of Work, Validation and Interfaces.

Revision note (2026-12-03, keep lifetime): the keep prefix is also deleted on suspend, at the user's direction, matching the existing rule that the keep directory disappears at suspend.

Revision note (2026-12-03, mcode): recorded mcode's native storage and added the JSONL trim at restore.

Revision note (2026-12-03, host rsync): rsync is host-provided, baked into mj-built images and installed by host bootstrap, at the user's direction; the managed-binary decision is superseded.

Revision note (2026-12-03, transfer reopened): the user asked whether rsync was validated; it wasn't. The transfer choice is provisional, with append-offset plus whole-file fallback as the default candidate, pending Prototype B's measurement.

Revision note (2026-12-03, rsync delivery): if rsync is needed, it comes through an mj-owned mise layer (baked by mj image build, installed by the post-clone tools step), never by host installs; this supersedes the bootstrap-install wording in the host-rsync decision.
