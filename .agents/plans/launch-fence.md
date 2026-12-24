# Tie each worker launch to its own records, so no earlier launch can be mistaken for it or take its root

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It implements GitHub issue #1981.


## Purpose / Big Picture

Every Mjolnir session has a worker, the program `hel` (`hel.exe` on Windows), running on the session's target. The daemon starts a worker in the background and returns before the worker has claimed its folder, the worker root, by locking the file `worker.lock` inside it. Until the worker takes that lock, nothing on the target says a launch is under way: the root looks exactly like the root of a worker that has died. The worker also leaves two files about how its start went, a startup record (`worker-startup.json`) and an exit record (`worker-exit.json`), and these carry nothing that says which launch wrote them.

Several daemon decisions read those files. A slow launch can therefore be taken for a dead one, and records left by an earlier worker can be read as the outcome of a new one. A child can be marked failed for an old error; a failed wake can put a child back to Parked while its launch is still about to start; recovery after a daemon restart can settle a session from a stale "harness failed" record; and Resume, which clears the root before staging a new worker, can be overtaken by an earlier launch that was still on its way. The same gap exists on Linux, macOS and Windows.

After this plan, each launch has an identity, the daemon's existing durable restart operation ID. The daemon publishes that launch under `worker.lock` before starting it, the worker accepts it once under the same lock before doing anything else, and both records carry it. The daemon trusts only records of the launch it is waiting for, and a launch it has given up on is revoked under the lock, so it can never start afterwards. Windows sub-agents (Milestone 1b of `.agents/plans/target-operations-owner.md`) and Windows suspend and resume (Milestone 3 of `.agents/plans/windows-worker-suspend-resume-move.md`) are enabled on top of this.

To see it working, run the native interleaving tests in `Validation and Acceptance`: a launch paused before it takes the lock is released after a newer launch has been published, and it exits without touching the root's records, while the newer launch runs.


## Progress

- [x] (2026-12-12) Reconnaissance (report: `.mj/agents/4098c212ef2e1bcddae74ef25dab625b/recon.md` in the planning session's clone, not checked in) and design review by the oracle (`.mj/agents/5d55405af97735a89e6b131b180dd6d2`); the owner chose the cutover for workers started by today's build.
- [x] (2026-12-12) Plan reviewed by the oracle; findings folded in (recovery bypass, revisioned launch state, separate evidence files, live reload settings, one shipped protocol change).
- [x] (2026-12-13) Milestone 1 (inert groundwork; landed with Milestone 2 in one push): the launch-state record and its compare-and-set functions, the `publish-launch` and `revoke-launch` subcommands, tagged evidence files, and their native tests. Nothing launches through them yet, and no worker behaves differently.
- [x] (2026-12-13) Milestone 2 (the protocol change, pushed as one unit in 09564fc26 after 16 review rounds and five design check-ins): every launch path publishes and starts by operation ID; `worker run` accepts once before any side effect; consumers read only the launch's own evidence; resets revoke and keep the lock; failed launches and wakes revoke before they roll back; the one-time cutover with the owner's wait; upgrade regressions.


## Surprises & Discoveries

- Observation: the worker takes `worker.lock` before it reads `launch.json`, so a worker of today's build that starts after its settings file has been moved away exits before it can run an agent.
  Evidence: `go/internal/workerbin/main.go`, `acquireRootOwner` is called for `workerCommandRun` before the code commented "finished before anything reads launch.json".

- Observation: tying records to a launch is not enough for a failed wake. `settleFailedUnpark` (`go/internal/controller/controller_subagent_park.go`) and the child park state machine (`go/internal/core/state_child_park_machine.go`) put a child back to Parked whenever the worker looks dead, even with no exit record, and the pending launch can still start afterwards. The pending launch has to be revoked under the lock first.
  Evidence: oracle review of 2026-12-12.

- Observation: deleting a locked `worker.lock` on Linux or macOS lets the next process create a new file with the same name and lock it, so two workers each own "the" lock. Windows refuses to delete a file another process holds open, but that does not help against a launch that has not opened the file yet.
  Evidence: reconnaissance, `resetWorkerRoot` in `go/internal/controller/controller_resume_restore.go`.


## Decision Log

- Decision: a launch's identity is the operation ID of the daemon's existing durable restart intent (`store/database_worker_restart.go`, created by `StartWorkerDurablyWithAwsProfile` in `go/internal/workerstaging/worker_binary_process.go`). No new stored fact is added on the daemon side. Where an intent is begun without a desired build, the build actually staged is recorded on it before publication.
  Rationale: one owner per fact (`AGENTS.md`). The intent already precedes the spawn and survives daemon replacement. The worker build identifies an image, not an invocation; the process ID exists only after the process does; the worker's attempt ID (`--worker-attempt`) is crash and re-exec metadata.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: `worker.lock` is the single point where a launch is decided. The daemon publishes a launch, and the worker accepts it, each while holding that lock; the root's launch record (which launch is pending, accepted or revoked) is written only under it. No second lock is added.
  Rationale: a single serialized decision point (`AGENTS.md`). A separate lock would be a second owner of the same question, "who may run in this root". The design holds only if no reset ever deletes or replaces `worker.lock` or the launch record; Milestone 2 makes every reset keep them.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: the worker accepts its launch once, before any startup side effect. Under the lock it checks that the launch record names its own ID as pending and that its build and settings are the published ones, marks the ID accepted, and only then clears old records, truncates its log or writes a startup record. A worker whose ID is not pending exits without touching anything in the root. An ID that has been accepted is never launched again.
  Rationale: requirement 1 of #1981's third comment, and the reverse interleaving in which a delayed launch takes the lock just before a newer launch is published.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: when the lock is held at publication, publication returns "occupied" and the daemon uses its existing idle and drain machinery. It never stops the holder because of an earlier liveness probe.
  Rationale: a probe taken before publication says nothing about who holds the root afterwards; the frozen stop control acts on whoever owns the root when it runs.
  Date/Author: 2026-12-12, parent.

- Decision: workers started by a build without the fence are handled by a one-time wait. The first daemon of the fenced build, for each root whose last launch came from an older build and has not finished starting, waits for that launch to finish starting through the existing readiness wait (the worker serves, records an exit, or the existing startup timeout passes) before it publishes a fenced launch there. The cutover then moves the settings out of the old `launch.json` location under the lock, so a worker of the old build that still starts later exits before it runs an agent, and its untagged records are ignored.
  Rationale: owner's choice on 2026-12-12 ("we can wait for workers to start on startup this one time to avoid the problem"), instead of a separate fenced folder in every root with a layout migration. The wait is per root, as part of that session's recovery, so neither daemon startup nor daemon handoff waits for worker state.
  Date/Author: 2026-12-12, owner.

- Decision: the cutover leaves nothing in the root that an older build acts on. Under the lock it first finishes any committed reload the previous worker left pending, with the existing roll-forward (`worker.RollForwardPendingReloadIfAny`, the same step a starting worker runs today), then moves the settings out of `launch.json`, then writes the first launch state. Fenced workers use new names for every file an older build reads to decide to act, not only for evidence: in particular the pending-reload marker and its candidate settings. Milestone 2 lists those files from the code and tests that an older worker released after the cutover finds none of them.
  Rationale: the implementing child found that an older Unix worker rolls a pending committed reload forward before it reads its settings (`runWorker` in `workerbin/main.go` calls `RollForwardPendingReloadIfAny`, which rewrites `launch.json` from the candidate in `worker_runtime_reload_commit.go`). Moving `launch.json` alone would let a late older worker recreate it and run an agent. Finishing the reload during the cutover keeps the committed work, which discarding the marker would lose, and does exactly what the next worker start would have done. Each of the three steps is safe to repeat, so a crash anywhere is recovered by running the cutover again.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision: publication finishes any pending committed reload, under the lock, before it snapshots the settings into the launch's boot inputs; a fenced worker's startup never rolls a reload forward. The cutover is the first publication on a root, plus moving the settings out of `launch.json`.
  Rationale: the implementing child found that a fenced worker that dies after committing a reload and before applying it would otherwise leave publication snapshotting the old settings, while the accepted successor rolled the reload forward and booted from that stale snapshot. Only a running, accepted worker can commit a reload, and it holds the lock, so after a publication nothing can be pending until the next accepted worker commits one; the startup roll-forward has nothing to do. #1981's rule that a rejected launch must change nothing applies to workers accepting a launch, not to the daemon's publication, which is the authoritative step under the lock and does exactly what the next worker would otherwise have done. A crash during roll-forward is recovered by the existing roll-forward; a crash after it and before the launch state is written is recovered by publishing again with the same ID, which snapshots again.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision (superseded in part, see the next entry): the daemon never writes a worker's settings in the root. It stages the settings it wants (today written by `RefreshWorkerLaunchIfStale` and `WorkerLaunchRefreshPlan`) in a private per-launch staging file outside the lock, and publication applies them under the lock. Precedence stays what it is today, where the daemon's refresh is written first and the starting worker's roll-forward then overwrites it: a committed reload that is still pending wins over the staged settings, and the staged settings win over the current ones. Under the lock, publication runs these steps, each decided from files on disk so that repeating it after a crash gives the same result:
  1. Cutover, only on a root without launch state: if an older build's reload is pending, move its candidate folder to the fenced candidate location first, then write the fenced pending-reload marker. A late older worker that finds the old marker but no candidate fails its roll-forward and exits before running an agent. Then copy `launch.json` to the fenced current-settings file, remove `launch.json`, and remove the old marker. A retry that finds the old marker with the candidate already moved only writes the fenced marker; one that finds both settings files copies again, because nothing else writes the fenced file before the first publication.
  2. (Replaced by the next decision: settings arrive on `publish-launch`'s standard input, not from a staged file.) If a fenced reload is pending, roll it forward into the current settings, removing the marker last; otherwise write the settings sent as the current settings.
  3. Snapshot the current settings into the launch's boot inputs and write the pending launch state.
  Rationale: the implementing child found that recovery stages the daemon's settings before the restart, so on an existing root both `launch.json` and freshly staged fenced settings exist, and that after a crash between roll-forward and moving `launch.json` the two cases (stale old settings, or old settings carrying a committed reload) cannot be told apart. Keeping staged settings out of the root until the lock is held, and moving the older build's pending reload into the fenced form before touching `launch.json`, removes both ambiguities and keeps today's precedence. On Windows, where startup does not roll reloads forward today, step 2 keeps that policy.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision: there is no staged settings file on the target. The daemon sends the settings it wants on the standard input of `publish-launch` (through `core.RunWithInput`, which drains output while feeding input), and publication uses them only inside its locked step; they are never stored anywhere except as the outcome of that step. Step 2 becomes: if a fenced reload is pending, roll it forward into the current settings (the settings sent are not used), removing the marker last; otherwise write the settings sent as the current settings. A retry after a crash sends the same settings again, and the pending marker alone decides. Settings are small, so sending them while the lock and the session permit are held is a control step, not an upload; worker binaries are still uploaded before.
  Scope: the rule covers files that publication or a starting worker reads to decide a launch's settings. The managed-harness upgrade preflight's private temporary settings file, which only the preflight process reads while the old worker keeps running, is outside it and stays as it is; publication never reads that file, and the daemon sends the same settings again, with their digest, on `publish-launch`'s standard input.
  Rationale: the implementing child reproduced, with a real worker and a streamed transfer larger than 64 KiB, that a delayed transfer of a staged file can recreate it after publication has removed it, so a retry could apply stale settings over a committed reload. Every fix that keeps a staged file needs another marker or tombstone serialized with the lock; sending the settings with the command removes the file, the race and the ordering rule for it. Five findings in the cutover and staging pointed at the same cause: more than one file deciding one fact.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision: whether a pending reload still has to be applied is decided by its ID, not by whether its marker file exists. The launch record names the committed reload its boot snapshot already includes (the reload's operation ID, which the pending-reload marker already carries). Publication rolls a pending reload forward only when the marker's reload ID differs from the one the current launch record names; it then snapshots, writes the pending launch record naming that reload, and only then removes the marker. A marker whose reload ID the record already names is left over from an earlier step: publication (or acceptance, under the lock) removes it without applying it, and the settings sent apply as usual. A retry of the same publication finds its own pending record and keeps its snapshot.
  Rationale: the implementing child showed that removing the marker before the launch record exists lets a retry apply the sent settings over a committed reload, and that keeping the marker until after the record leaves a later step unable to tell a left-over marker from a reload a running worker committed after acceptance. A reload ID in the record answers both, in the same way the fence answers "which launch" with a launch ID.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision: publication and acceptance keep these invariants, from the oracle's crash and interleaving table of 2026-12-12 (report `.mj/agents/5d55405af97735a89e6b131b180dd6d2`):
  1. Settings sent on standard input are used only when complete: strictly decoded and checked against a digest the daemon sends with them. A truncated or empty input changes nothing.
  2. There is one publication path. A pending launch is never replaced in place: publishing B over a pending A first revokes A (compare-and-set), and only then changes any shared file, the installed image included.
  3. A same-ID retry never takes a new snapshot; it may only dispatch again. An accepted or revoked ID never becomes pending.
  4. A pending reload's marker and its candidate stay until the pending launch record that includes the reload is durable; applying a reload and retiring its candidate are separate steps, and neither the retirement nor the abandoned-candidate sweep runs before that record. The included reload ID is kept through revocation and acceptance.
  5. Cutover syncs each directory it changes before the next step (fenced candidate parent before the move; both directories after it; the old `launch.json` removal before the old marker is retired). On Windows the directory sync is a no-op, so its crash analysis covers process crashes only.
  6. A running worker's live reload or live sync advances the launch record's revision when it changes the current settings, so a publication formed before that change fails its compare-and-set and the daemon forms it again from current state.
  7. Revocation and reset advance the revision even when nothing is pending (including a root with no launch state), hold the lock through a reset, keep the revision and `worker.lock`, and finish an interrupted reset before any publication. A revision written for this purpose never skips an unfinished cutover.
  8. Acceptance checks revision, pending ID, running build and boot inputs, then consumes once; it finishes a left-over marker's cleanup before the worker serves; a POSIX re-exec inherits the acceptance.
  Rationale: closing the remaining windows in one pass instead of one per round; each rule uses the existing revision and ID mechanism.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: launch-state commands (read, revoke, reset) never stage or upload a worker; they run with the root's installed worker. A root whose installed worker is absent or predates the fence (it does not know the subcommand: old CLI usage status, command not found, or a missing executable) is a legacy root and keeps today's behaviour until its first publication performs the cutover. Known limit, accepted as part of the owner's one-time cutover: on a legacy root a reset or a dead settlement cannot advance the revision, so a first publication delayed from an abandoned daemon operation (revision 0 expected) could still land after it. The next legitimate publication then finds an unexpected pending ID and revokes it by revision; a worker could run that stale launch only if a delayed dispatch also arrives first. The window exists only until a root's first fenced publication.
  Rationale: the implementing child showed that running these commands with a staged control worker could upload under the session permit, which the plan forbids; no downgrade means a root with launch state always has an installed worker that supports the commands.
  Date/Author: 2026-12-13, parent, after the implementing child's finding.

- Decision: a launch ID names one boot, not one worker permit. The first boot under a permit uses the permit's operation ID; each later boot under the same permit uses that ID with a boot sequence suffix (`<operation ID>.2`, `.3`, …) kept by the permit. The permit owns exactly its own boot IDs, and the ownership checks that compare a permit with a durable intent accept those IDs. IDs stay unique and are never reused, because operation IDs are and the sequence only grows within one permit.
  Rationale: full-suite validation found that one lifecycle operation can boot twice (a failed suspend relaunches after the first launch was accepted and its worker exited); reusing the permit's ID made the second publication fail with "already-accepted", leaving the parent in Closing. An accepted ID must never be relaunched, so the second boot needs a new ID.
  Date/Author: 2026-12-13, parent, after full-suite validation.

- Decision: whether a root is fenced is decided only by the presence of its launch-state record. The cutover therefore writes that record first, in a cutover state with no pending launch, before it moves any reload candidate, marker or settings; it then performs the moves and the publication completes it. A root whose record is in the cutover state is fenced for every reader, and the next publication finishes the cutover steps (each repeatable) before it publishes.
  Rationale: a child found that a crash after the cutover moved files but before the first record was written left a root classified as legacy whose legacy marker and settings were already gone, so readers that choose the layout by root state would read missing legacy files. One fact, written first, removes the mismatch. Older workers ignore the record's new name, so writing it first does not change what they can act on.
  Date/Author: 2026-12-13, parent, after a child's finding.

- Decision: one layout value per root, derived only from persisted state. `core.WorkerRootLayout` names every file whose name differs between a legacy and a fenced root: current settings, pending-reload marker, reload candidate and abandoned-candidate folders, startup and exit evidence, and whether evidence must carry a launch ID. A root is fenced exactly when its launch-state record exists (any state, including an unfinished cutover); this is read without asking the installed worker whether it supports the fence: in process for a local root, a file test over SSH on POSIX, and `where.exe` on Windows (no PowerShell, no shell). A failed read is an error, never "legacy". Every reader and writer of those files gets its names from the layout value; a test fails if production code names one of these files anywhere else, with explicit exceptions for the frozen stop/holder/liveness controls, the cutover, root reset, and the one-time legacy wait. Installed-worker capability (does the program know `read-launch`) is a separate question, used only to choose which program runs a fence command.
  Also: a root reset retires the legacy launch inputs (`launch.json`, the legacy pending-reload marker and candidates) under the same lock before the reset root can be used, so a late pre-fence worker cannot boot from them between the reset and the first publication (`worker/reset_root.go`, `controller.resetLegacyWorkerRoot`).
  Rationale: three review rounds in a row found readers that chose the old or new name wrongly or not at all (7 of 10 findings). The owner chose on 2026-12-13 to keep the renames, because dropping them would let a late pre-fence worker run a revoked launch and lose a committed reload (oracle's counterexample: `workerbin.runWorker` rolls a pending reload forward before reading settings), and to remove the category by construction with one layout value and a test.
  Date/Author: 2026-12-13, owner (`tighten_layout`), on advice of the oracle.

- Decision: an operation that must run a fence command (read, revoke, reset) uses the daemon's current worker build prepared for that operation whenever the root's installed worker cannot run it. Recovery prepares its candidate before its fence reads on every platform, not only Windows. Restore (resume, fresh-target and in-place) stages the current worker it installs anyway before the reset and always resets under the root lock with it, for legacy roots too: that reset retires the legacy launch inputs and performs the cutover, so the separate unlocked legacy reset is deleted. This supersedes the 2026-12-13 rule that a reset leaves a legacy root legacy. `WorkerInstallRequired` remains only where no current worker is prepared at all.
  Also: the one-time legacy wait keeps the pre-fence readiness rule on Windows — untagged startup and exit records of a free root are diagnostic only and never end the wait as a failed boot.
  Rationale: review round 4 found that recovery on POSIX returned WorkerInstallRequired before reaching its own binary preparation (so it could never recover), that restore ran the legacy cleanup outside the lock on the first restore of a pre-fence root, and that choosing the reset by installed-worker capability let a fenced root take the unlocked path. Preparing the current worker first answers all three with one rule and removes a code path.
  Date/Author: 2026-12-13, parent, after review round 4.

- Decision: a root whose record is in the cutover state is settled before anyone reads it. Every daemon reader obtains the layout through one function that, on finding a cutover record, first runs a `finish-cutover` fence command (under `worker.lock`, repeatable, the same steps publication runs) with the installed or prepared current worker, and only then returns the fenced layout. No reader interprets a half-migrated root.
  Rationale: review round 5 found that writing the record first (chosen so a crash after the file moves cannot leave a legacy-looking root without its legacy files) leaves the opposite window: a record that says fenced while the committed Move's marker and settings still have legacy names, so Move repair missed a committed Move. No ordering of the steps alone removes both windows; finishing the cutover before reading does.
  Date/Author: 2026-12-13, parent, after review round 5.

- Decision: a fenced root whose installed worker was deleted or replaced by hand is reported with a clear `WorkerInstallRequired` error naming the root, not repaired. Installs are hard links from the content-addressed worker store and promotion renames over the old file, so a normal install, collection or crash does not leave a fenced root without its installed worker; only manual action does. The prepared-worker fallbacks already built (recovery prepares on demand; restore installs the current worker before its locked reset) stay; no further fallback is added without a supported way to reach that state. An older fenced release left after a normal daemon upgrade is a different, supported case.
  Rationale: owner's choice on 2026-12-13 (`scope_out_deletion`), after review rounds 4–6 kept finding further variations of repairing a root whose installed worker was missing; the owner has said Mjolnir need not defend against manual interference. Oracle: conditional agreement, provided existing recovery support stays.
  Date/Author: 2026-12-13, owner.

- Decision: every control operation that changes the launch record (publish, revoke, reset, finish-cutover) runs inside one locked entry point that settles the root first: under `worker.lock` it completes an interrupted reset (the durable reset marker), rereads the record, completes an existing unfinished cutover, and only then performs the operation's own compare-and-set against that settled record. The per-operation finish calls are removed. An operation that itself creates a reset or cutover still completes it before returning. Deleting the reset marker is synced before any later revision is written. A worker accepting its launch never settles or cleans up: it already holds the lock, and it refuses without changing anything while a reset marker exists or the record is not pending for it.
  Also: each dispatch's log file is named by its launch ID and appended to on a resend of the same ID, so a duplicate dispatch cannot truncate the winner's output; earlier launches' logs (log names only, never the launch record) are removed when a new launch is published.
  Rationale: owner's choice on 2026-12-13 (`settle_in_one_place`). Review rounds 7–9 each found one more locked operation that did not finish an interrupted reset or cutover before its own change (R9: a revoke after an interrupted reset left every later restore and launch failing). Putting the settlement in the one function every operation uses removes that category. The durable reset marker stays: recovery and restart can publish into a root without going through restore, so a partly cleared root must remain recognisable. Oracle: conditional agreement on these conditions.
  Date/Author: 2026-12-13, owner.

- Decision: the daemon-to-worker control contract (`stop`, `liveness`, `holder`) stays frozen. `liveness` still reports dead when the lock is free; decisions that act on "dead" learn about a pending launch from the launch record, not from a changed `liveness`.
  Rationale: `AGENTS.md`; stopping an older worker must never need the daemon's new build. The compatibility tests in `go/internal/worker/worker_control_contract_windows_test.go` and `go/internal/workerstaging/worker_binary_tests_unix_test.go` keep guarding it.
  Date/Author: 2026-12-12, parent.

- Decision: the launch protocol changes in one pushed unit (Milestone 2). Groundwork that changes no launch and no worker behaviour may land earlier (Milestone 1).
  Rationale: any released build that writes tagged records but does not accept launches under the lock would become a second kind of old worker that the cutover has to handle: a delayed launch of it would take the lock and could clear the new evidence. The oracle found this in the first version, which shipped record tagging alone.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: the launch-state record carries a revision, and every publication, revocation, acceptance and reset is a compare-and-set on the expected revision and state, not only on the ID. A reset first revokes any pending launch, under the lock, and then clears the root.
  Rationale: a delayed publisher comparing only IDs could undo a revocation; a reset that clears without revoking could let a pending launch start into the cleared root.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: the launch-state record holds only the current launch; it keeps no history of earlier IDs. "An accepted or revoked ID never becomes pending again" is guaranteed by two facts together. On the target, the revision compare-and-set rejects a request formed from an older state, so a replayed or delayed publication cannot succeed. On the daemon, an operation ID is minted fresh for each worker permit (`core.NewCommandID("worker-owner")` in `store/worker_lifecycle.go`) and never reused, and the daemon publishes only the ID of the session's current durable restart intent, checking under that permit, just before publication, that the intent is still the session's current one (as `RecordWorkerRestartAwsProfile` checks ownership). An intent that is finished or revoked is deleted or replaced and its ID is never current again, so no daemon can form a fresh publication of it.
  Rationale: the implementing child showed that a record holding only the current ID cannot, by itself, refuse a fresh publication of an older ID (publish A, accept A, publish B, revoke B, publish A at the current revision). Keeping every terminal ID on the target would make the record grow without bound and need its own cleanup. The daemon already owns the fact "which launch is current"; the target only has to refuse stale requests.
  Date/Author: 2026-12-12, parent, after the implementing child's finding.

- Decision: a fenced worker writes its startup and exit evidence to new file names that no older build knows, and the fenced daemon reads only those. The old file names are left to older builds.
  Rationale: a delayed worker of an older build can still take the lock once after the cutover; it clears and writes only the old file names, so it cannot erase or fake a fenced launch's evidence. Only a fenced worker's rejection can promise it changed nothing at all.
  Exception: after accepting its launch, a fenced worker also writes its process identity (PID and process birth) at the old startup-record path, because the frozen `holder`, `stop` and Windows `liveness` controls of older builds identify the lock holder only from that file (`worker/worker_stop.go`). The fenced daemon never reads that copy for any launch decision; it only keeps older controls able to find and stop a fenced worker. While the fenced worker runs it holds the lock, so no older worker can overwrite the copy; after it exits the copy is stale, as the frozen controls already expect when the lock is free. A real-worker test runs the previous release's controls against a running fenced worker.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: separate a launch's boot inputs from the settings a running worker changes. Publication snapshots the current settings into the launch's own unchangeable copy; the worker boots from that copy. A running worker's live reload or live sync, which already holds the lock, keeps updating the current settings in place and does not publish a launch. The next publication snapshots them again. No staging, sync, reload or reset ever writes the retired `launch.json` path again.
  Rationale: live reload already holds `worker.lock` (`worker_runtime_unix_dispatch.go`, `worker_runtime_reload_commit.go`, `worker_runtime_unix_live_sync.go`); making it take the lock again or publish a boot would deadlock or create a launch nobody started.
  Date/Author: 2026-12-12, parent, on advice of the oracle.

- Decision: on Windows every step is a `hel.exe` subcommand or the same Go function in process; no PowerShell. On POSIX the steps are the same Go subcommands run directly, not shell scripts.
  Rationale: owner rule of 2026-12-10, and Windows inherits Linux policy: the fence is one design on every platform.
  Date/Author: 2026-12-12, parent.


- Decision: the end-to-end scripts that start a worker directly publish a launch through the product commands (`tests/e2e/worker_launch.py`: read the record, publish the settings with their digest, require `published`, reread, then run with the launch ID), and read worker-root file names from the root's layout. There is no test-only way to start a worker without a published launch.
  Rationale: a bypass would be a second way to start a worker, which the fence exists to remove, and the reliability test would stop exercising the real launch path. Owner decision at review check-in #4.
  Date/Author: 2026-12-13, owner.

- Decision: a permit finishes its own current boot's restart intent only through `WorkerPermit.FinishRestart`, which deletes exactly `BootID()`. Upgrade paths keep the boot ID they captured right after begin; code that settles an intent it observed keeps that intent's own ID. An accepted launch binds the fenced layout and its launch ID without reading the root, and every step that can fail after acceptance runs inside the region that writes the exit record, with old records cleared first.
  Rationale: round 15 found a successful retry (`<op>.2`) left behind because two sites finished `OperationID()`, and a reload-marker failure after acceptance that left no exit record. Both were instances of patterns seen in earlier rounds (two names for one fact; a gap between a commit point and its evidence). Owner decision at review check-in #5; the oracles advised against a load-and-check, which could retire a newer boot's intent.
  Date/Author: 2026-12-13, owner, on advice of the oracle.

- Decision: an accepted worker keeps master's shared `worker.log` with rotation; only the dispatch log before acceptance is per launch ID.
  Rationale: declined round-16 finding. After acceptance one worker owns the root, so the shared log cannot be truncated by a duplicate dispatch, and the launch-tagged exit record carries the recent log tail.
  Date/Author: 2026-12-13, parent.

## Outcomes & Retrospective

Landed on master in 09564fc26 (2026-12-13). Every launch path publishes a launch under `worker.lock` and starts the worker by its ID; a worker accepts once before any side effect and refuses any other start with status 75; evidence is tagged with the launch ID; resets, recovery and failed wakes revoke or settle under the lock; workers started by an older build are cut over once. Validation: full suites of the changed packages, the isolated upgrade test from 3.4.0 (twice, including suspend and resume), native Windows fence tests, and the reliability chaos test through the new launch helper.

The review took 16 rounds. After round 9 the findings were seams with older code rather than flaws in the lock-and-record protocol: a second name for one fact at one call site, or a step between a commit point and the code that records evidence about it. Fixing those by construction (one owner method, one recorded region) ended them.

Left open: #2115 (a `worker stop` that once found the lock held with no live process, not reproduced in 37 runs), #2114 and #2113 (stale end-to-end scripts on master), #2116 (isolated test children read the host config).


## Context and Orientation

The daemon (`go/internal/daemon` over `go/internal/controller`) decides when a session's worker starts. The shared start path is `StartWorkerDurablyWithAwsProfile` in `go/internal/workerstaging/worker_binary_process.go`: it loads or creates a durable restart intent (stored by `go/internal/store/database_worker_restart.go`, holding `OperationID`, target and desired build), settles an existing intent when the frozen liveness probe says the worker is dead, moves the intent to awaiting readiness, and starts the worker with `StartWorkerCommand` in the same file. On POSIX that command runs the root's `hel worker run --root R --config R/launch.json` under `nohup … &` (or `engine exec --detach` for a container) and returns at once. On Windows `targets.WindowsTarget` (`go/internal/targets/targets_windows_target.go`) runs `hel.exe worker launch`, and `launchDetachedWorker` in `go/internal/workerbin/main_windows.go` spawns `worker run` and returns its process ID. Provisioning, restart, Resume, upgrades and a parked child's wake all use this path.

The worker's side is in `go/internal/workerbin/main.go`. For `worker run` it takes the root lock (`acquireRootOwner`, implemented by `WorkerRootOwnerAcquire` in `go/internal/worker/worker_runtime_root_owner.go`), then prepares startup (on POSIX `PrepareStartup` in `worker_runtime_root_owner_unix.go` clears earlier records and rotates the log before the login re-exec, keeping the lock across it; on Windows `main_windows.go` clears records and prepares crash output), then writes the startup record (`go/internal/worker/worker_runtime.go`), runs, writes the exit record (`go/internal/worker/exit_record.go`) and releases the lock. The settings file `launch.json` is also rewritten later by a live worker when it commits a reload (`worker_runtime_reload_commit.go`) and by the daemon's upgrade refresh (`workerstaging/worker_binary_upgrade.go`); it is decoded strictly (`core/worker_launch.go`).

The decisions that read the records or the lock, and what a stale or early record can do to each today:

- Readiness (`go/internal/sessionruntime/readiness.go`): on POSIX, records end the wait for a connection and can report a refusal; a stale record can fail a new boot. On Windows records are diagnostic only during this wait (since #2012), so a failure before the relay opens shows as unknown at the startup timeout.
- `WorkerProbeDiagnosis` (`worker_binary_process.go`) turns an exit's harness failure into a typed cause; provisioning, Resume and restart call it.
- Recovery after a daemon restart (`go/internal/sessionruntime/session_manager_recovery.go`): reads the exit record of a dead worker, can register no-space or settle a harness failure instead of restarting, and settles a dead intent before beginning a new one; `core/state_worker_restart_machine.go` lets "dead" win over a pending intent.
- Move settlement (`committedInPlaceFailure` in `controller_move_session_settle.go`) can attribute an unrelated exit to a committed reload.
- Failed wake (`settleFailedUnpark` in `controller_subagent_park.go`) can mark a child Error for an old failure, or roll it back to Parked while its launch is still pending.
- Root reset (`resetWorkerRoot` in `controller_resume_restore.go`): clears the root in place before a new worker is staged.
- Recovery restart (`restartOwnedWorkerWithPrepared` in `session_manager_recovery.go`) runs a control plan that `workerlaunch/worker_launch.go` built before the intent existed: a blind `stop` followed by `StartWorkerCommand`, under the "worker recovery swap" admission. It bypasses `StartWorkerDurablyWithAwsProfile` and must be rebuilt.
- After a launch is ready, `finishWorkerRestartWith` (`store/database_worker_restart.go`) deletes the intent, so from then on the daemon has no expected ID; the target's accepted state is the authority.
- Other direct callers of the liveness probe are listed in the reconnaissance report; each is reviewed in Milestone 2 for whether a false "dead" changes or destroys state.

Existing tests to build on: `TestWindowsProbePausedLaunchAndDeniedAccess` and `TestWindowsTwoLaunchesHaveOneRootOwner` (`go/internal/workerbin/windows_probe_native_test.go`) pause a launch and check mutual exclusion; `sessionruntime/readiness_test.go` covers old records and unknown ownership; `session_manager_recovery_restart_test.go` and `session_manager_recovery_isolated_test.go` cover durable restart and stale recovery; `session_manager_local_windows_recovery_test.go` covers local Windows. None tests a newer launch superseding a paused one, or a reset.


## Plan of Work

Milestone 1 lays inert groundwork. In `go/internal/worker`, beside `WorkerRootOwnerAcquire`, add the launch-state record (for example `worker-launch-state.json` in the root: revision, operation ID, state pending, accepted or revoked, build digest, and the path of the launch's boot inputs) and its compare-and-set functions, each run while holding `worker.lock` without startup preparation. Add the worker subcommands `publish-launch` and `revoke-launch` over them (declared in `go/internal/workerbin/cli.go`), callable in process for local targets. Define the fenced evidence file names. Add native tests of the record under concurrent publishers and revokers on Linux and Windows. No launch uses any of this yet.

Milestone 2 changes the protocol, in one push:

1. Launch by ID everywhere. `StartWorkerDurablyWithAwsProfile` records the staged build on its intent, stages the boot inputs privately, publishes the intent's operation ID with `publish-launch` (expected revision and state from the target), and starts `worker run` with that ID. Rebuild the recovery restart in `workerlaunch/worker_launch.go` and `restartOwnedWorkerWithPrepared` the same way at execution time, from the durable intent, without the blind stop. Thread the ID through both Windows `worker launch` forms and the child process `launchDetachedWorker` spawns. Confirm that no path launches an older installed build; route any that does through the existing refresh first.

2. Accept once. `worker run` with an ID takes the lock, compares the launch state, and either marks it accepted and continues, or exits at once, touching nothing. Only then does it clear old evidence, rotate its log or write a startup record, all at the fenced file names. A POSIX login re-exec inherits the lock and the accepted state and does not accept again. A `worker run` without an ID (an older image left in a root) is rejected before any preparation.

3. Read only this launch's evidence. Readiness, `WorkerProbeDiagnosis`, recovery's exit reading, Move settlement and the failed wake read the fenced evidence of the expected launch: the intent's ID while it exists, the target's accepted ID after `finishWorkerRestartWith` has removed it. Evidence of another launch, or none, is unknown. A settled worker's own no-space or crash evidence keeps its existing handling, and a Move reload ID is never compared with a boot ID. On Windows the matching evidence stops being diagnostic only.

4. Revoke before acting on "dead". Failed-launch and failed-wake handling, recovery's settling of a dead intent, and every root reset first revoke the pending ID; they act on "dead" only when it is revoked, or accepted and the lock is free. Re-observing after a lost acknowledgement uses the same ID and dispatches again only while it is still pending; a duplicate dispatch can only lose the acceptance. Every enabled reset (POSIX Resume and any other caller of `resetWorkerRoot`) revokes first and keeps `worker.lock` and the launch state in place. A publication that finds the lock held returns "occupied" for the existing idle and drain machinery.

5. Cutover, with the owner's one-time wait. A root with no launch state is a root last started by an older build. If that session's intent shows an older build's launch that has not finished starting, the daemon first waits for it through the existing readiness wait, outside the "worker recovery swap" admission; a root with no such launch does not wait. Then, under the lock (or "occupied" for a running older worker, which goes through normal idle replacement), it finishes any pending committed reload with the existing roll-forward, moves the current settings out of `launch.json` into the new settings location, and writes the first launch state. A crash between any two steps is recovered by running the cutover again: the roll-forward finds nothing pending, and settings already at the new location are used without needing `launch.json`.

6. Regressions, in isolated instances and natively on Windows: a worker of the previous release paused before it takes the lock, released both before the fenced launch takes the lock and after the fenced worker has exited; check that it runs no agent and that the fenced evidence is untouched. On Unix, repeat with a real committed reload left pending by the previous worker: the cutover finishes it, and the released older worker still runs no agent.

## Concrete Steps

Work in a worktree of this repository at `origin/master`. From `go/`:

    ./scripts/go-dev build ./...
    ./scripts/go-dev test ./internal/worker ./internal/workerbin ./internal/workerstaging ./internal/sessionruntime ./internal/controller -run 'Launch|Readiness|Recovery|Unpark|Reset|Liveness' -count=1
    ./scripts/go-dev vet ./internal/worker ./internal/workerbin ./internal/workerstaging ./internal/sessionruntime ./internal/controller
    GOOS=windows ./scripts/go-dev vet ./internal/worker ./internal/workerbin ./internal/workerstaging ./internal/sessionruntime ./internal/controller
    GOOS=darwin ./scripts/go-dev vet ./internal/worker ./internal/workerbin
    golangci-lint run ./...

Check that each filter ran tests. Native Windows tests run on the Windows test computer by cross-compiling test binaries (`GOOS=windows go test -c`) into a private scratch folder there and removing it afterwards; do not install anything on its PATH and never touch `%USERPROFILE%\.local\share\hel` by hand. Run macOS-specific checks on the Mac test host when lock or reset behaviour differs there.


## Validation and Acceptance

Each case below runs against real worker processes and real lock files on Linux and natively on Windows; container and local POSIX targets are covered where their start command differs.

- Paused earlier launch: launch A is paused before it takes the lock; the daemon publishes B with a different build and settings and starts it; A is released. A exits without changing any record, log or setting in the root, and B alone runs.
- Reverse: A takes the lock and accepts before B is published. Publishing B returns "occupied", and nothing stops A because of a probe taken before.
- Lost acknowledgement: the daemon is replaced between publishing B and seeing it start; the next daemon re-observes B by its ID and starts it only if it is still pending, never twice.
- Revocation: a wake whose launch looks dead revokes it before rolling the child back to Parked; releasing that launch afterwards does nothing.
- Stale records: an exit record from an earlier launch (no space, harness failure) does not fail, settle or diagnose a new launch, in readiness, recovery, Move settlement or wake.
- Reset: after every enabled reset, `worker.lock` is the same file (same inode on POSIX; never deleted on Windows) and the launch record is intact.
- Delayed publisher: a publication carrying an old expected revision after a revocation fails and leaves the launch revoked.
- Stale intent: a daemon-side publication for an intent that is no longer the session's current one is refused before it reaches the target.
- Crashes: after acceptance before the startup record; between publication and dispatch; between moving the settings and writing the first launch state.
- Re-exec: a POSIX worker that re-execs for its login environment keeps its accepted ID and is never accepted twice.
- Recovery restart: a daemon restarted while a worker is dead restarts it through publication by ID, with no blind stop.
- Cutover: the isolated-instance upgrade regressions in step 6 of `Plan of Work`.
- The control contract compatibility tests still pass unchanged.

Milestone 1 is accepted when the launch-state record passes its concurrency tests on Linux and Windows and no existing behaviour changed. Milestone 2 when every case above passes on Linux and on the Windows test computer.


## Idempotence and Recovery

Publication, acceptance and revocation are compare-and-set steps on a revision under the lock, so repeating one with the same expected revision is harmless and a crash between steps leaves a state the next daemon can read: pending (start it, or revoke it), accepted (a worker owns or owned the root), or revoked. The cutover is safe to repeat: a root that already has a launch state skips it, and one whose settings were moved but whose launch state was not written finishes it. Tests use isolated instances and private scratch folders; stop isolated daemons at the end.


## Artifacts and Notes

The reconnaissance report and the oracle's review are in the planning session's report directories named in `Progress`. Issue #1981's comments list the requirements and test interleavings this plan follows.


## Interfaces and Dependencies

In `go/internal/workerbin`, add the subcommands `publish-launch` and `revoke-launch` (declared in `cli.go`), each taking the root, the operation ID and the expected revision as arguments and printing a typed result (`published`, `occupied`, `revoked`, `already-accepted`, `already-revoked`, `unexpected-revision`). Implement them once in `go/internal/worker` beside `WorkerRootOwnerAcquire`, so local targets call the same functions in process. `worker run` gains the launch ID argument. Fenced startup and exit evidence carry the launch ID and live at new file names; readers treat evidence of another launch, or none, as unknown.

Windows sub-agents (`.agents/plans/target-operations-owner.md`, Milestone 1b) need Milestone 2. Windows Resume (`.agents/plans/windows-worker-suspend-resume-move.md`, Milestone 3) needs Milestone 2's reset rule applied to the Windows reset path. When the target-operations owner exists, the publication and revocation steps move behind it like any other target step.


Revision note (2026-12-12): first version, written by the parent from the reconnaissance report, the oracle's design review and the owner's choice of a one-time wait for workers started by the previous build.

Revision note (2026-12-12): added the publication and acceptance invariants from the oracle's crash and interleaving table.

Revision note (2026-12-12): a pending reload is now applied or skipped by comparing its ID with the reload the launch record already includes, after the implementing child found a crash window between applying a reload and recording the launch.

Revision note (2026-12-12): the staged settings file is removed; the daemon sends its settings on `publish-launch`'s standard input, after the implementing child reproduced a delayed transfer recreating the staged file after publication had removed it.

Revision note (2026-12-12): the daemon now stages settings privately and publication applies them under the lock, with a committed reload taking precedence as today, and the cutover converts an older build's pending reload to the fenced form before removing `launch.json`, after the implementing child found the staged settings and a crash during cutover made the outcome ambiguous.

Revision note (2026-12-12): every publication, not only the cutover, now finishes a pending committed reload before snapshotting the settings, and fenced worker startup no longer rolls reloads forward, after the implementing child found a fenced worker could otherwise boot from stale settings.

Revision note (2026-12-12): the cutover now finishes a pending committed reload under the lock before moving the settings, and fenced workers rename every file an older build acts on, after the implementing child showed that a late older Unix worker would otherwise recreate `launch.json` from a pending reload.

Revision note (2026-12-12): after the oracle's review of the plan, record tagging no longer ships alone (it would have created a second kind of old worker); the launch state is revisioned and resets revoke first; fenced evidence uses new file names; boot inputs are separated from live settings; the recovery restart that bypassed the durable start path is rebuilt; the wait applies only to roots with an unfinished older launch; crash and re-exec cases were added.
