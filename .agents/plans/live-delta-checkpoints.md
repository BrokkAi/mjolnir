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
- [ ] Per-harness native write patterns (latest versions) and the final choice between rsync and append-offset.
- [ ] Milestone 0, prototypes: a journal rebuilt from streamed events recovers a worker; per-harness tolerance of a live-copied native session.
- [ ] Milestone 1: live Git capture.
- [ ] Milestone 2: the session mirror, the worker's checkpoint view, sync transport and triggers.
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

- Decision (pending the per-harness check): native files are transferred with rsync, unless the latest version of every harness writes its session files append-only or by atomic replace. In that case the worker's own append-offset sync is used, after any needed pin upgrades (Grok in particular).
  Rationale: user ruling. rsync handles in-place rewrites but needs a compatible binary on every target and an exec wrapper per transport. Append-offset needs nothing new on targets.
  Date/Author: 2026-12-03, user.


- Decision: on EC2 targets, the keep directory is synced to S3 by the instance itself, not by the daemon. It is pushed at the same triggers as the checkpoint sync, and a replacement or restore destination pulls it. Sync is file-granular ("upload what changed", as `aws s3 sync` does), because keep files are mostly written once. Keep data is not versioned with checkpoint generations: restore takes the latest. Checkpoints stay solely in the daemon's mirror.
  Rationale: user direction ("leave chkpt syncing to daemon, but add a field for s3 bucket where we push .keep"). Keep data can be large and is needed only by the next instance. Sending it in-region from the instance avoids the daemon's link and keeps checkpoint ownership in one place.
  Date/Author: 2026-12-03, user and plan author.

- Decision: credentials come from an EC2 instance profile, never from static keys copied to the instance. By default, `mj ec2` idempotently creates one clearly named, mj-tagged role and instance profile (for example `mj-ec2-instance`). Its policy is least-privilege: list, get, put and delete on the keep bucket and prefix only. It is created only when keep sync is enabled. Override: `instance_profile = "<existing name>"` on the EC2 target uses an organization-provided profile, and mj creates nothing.
  Rationale: the user asked whether creating roles is standard practice for a tool that uses EC2. It is AWS's recommended credential mechanism for instances, and comparable tools create their own instance roles (SkyPilot's `skypilot-v1`, Ray's `ray-autoscaler-v1`, EKS node-group and Batch instance roles). The override covers organizations that forbid `iam:CreateRole` or `iam:PassRole`.
  Date/Author: 2026-12-03, user and plan author.

- Decision: the default works with no configuration. On first use, mj creates one bucket per AWS account and region, named `mj-keep-<account-id>-<region>`: public access blocked, default encryption on, a lifecycle rule that aborts incomplete multipart uploads, and versioning off. The layout is one prefix per session, deleted when the session is destroyed. Overrides on the EC2 target: `keep_bucket = "s3://bucket/prefix"` uses the user's own bucket; `keep_bucket = "off"` disables keep sync, so the keep directory travels only on Move, as today.
  Rationale: user ruling: "a reasonable default for almost everyone, can override if necessary". Account and region make the name globally unique, and same-region placement avoids transfer charges.
  Date/Author: 2026-12-03, user and plan author.

- Decision: the worker on an EC2 spot instance watches the instance-metadata interruption notice and, on notice, runs an immediate final sync: the checkpoint to the daemon and the keep directory to S3. Detecting a terminated instance through the AWS API, as definitive evidence that the target is gone, and replacing the instance automatically, are recorded as follow-ups, not part of this plan.
  Rationale: about two minutes of warning is usually enough for a delta sync, which turns most interruptions into a clean save. The user scoped automatic failover out earlier.
  Date/Author: 2026-12-03, plan author.

## Outcomes & Retrospective

Not started.


## Context and Orientation

(To be completed when the transfer decision is final.)


## Plan of Work

(Draft; to be completed when the transfer decision is final.)

Milestone 0, prototypes. First, rebuild a journal from the relay events the daemon received for a real recorded session, pair it with the worker's snapshot, and recover a worker from it in a test, showing that the chain and digest checks pass. Second, for each harness, copy its native session files while a turn is running, then resume the harness from the copy in an isolated instance, and record which harnesses tolerate it.

Milestone 1, live Git capture. Capture the origin delta with tracked working state through a private index while the agent keeps running. Pin refs, read a stable index, and retry on transient inconsistencies or locks. Record an in-progress merge or rebase without aborting it. Never save untracked files; suspend keeps its warning.

Milestone 2, the session mirror and sync:

- **Mirror:** a per-session directory under the daemon's data directory, holding the relay snapshot and journal, native files, launch state and the Git delta. A manifest written last and atomically defines each generation, and unchanged files are hard-linked from the previous generation.
- **Checkpoint view:** the worker builds it with hard links and the SQLite online backup, so the copy is taken from stable inodes.
- **Transport:** rsync or append-offset, depending on the pending decision.
- **Triggers:** turn end, the post-tool-call ref check, and suspend.

Milestone 3, restore from the mirror as crash recovery, for Resume onto another target and for Move. The daemon's projection never runs ahead of the mirrored journal, because the mirror journal is appended in the same step that applies each page.

Milestone 4, switch over:

- Suspend becomes stop processes, final sync, then teardown, and Move uses the mirror.
- Legacy checkpoint archives remain restorable.
- The quiesced capture path and its staging are removed.
- Hosts removed from mj's configuration count as gone: reuse commit 0db5f4e78 from the shelved branch.

Milestone 5, the keep directory on EC2. In `mj-cli/src/ec2.rs` and the EC2 target configuration, add `keep_bucket` and `instance_profile`. Create the default bucket and the instance role and profile idempotently on first use, and attach the profile when launching instances. The worker pushes the keep directory at the sync triggers and pulls it on restore. Destroy deletes the session's prefix. The worker watches the spot interruption notice and runs a final sync when it arrives.

Milestone 6, end-to-end as in Purpose, plus a simulated interruption notice on an EC2 test instance.

Revision note (2026-12-03): added the EC2 spot goal, the keep directory in S3 (managed default bucket and instance profile, overrides), and the interruption-notice trigger, at the user's direction.
