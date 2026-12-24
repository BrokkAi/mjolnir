# Make Suspend fast when a clone is full of disposable files

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain it in accordance with `.agents/PLANS.md`.


## Purpose / Big Picture


Suspend saves a session's Git state and logs, then deletes its clone. A clone can also hold millions of files that Suspend does not save: ignored build output, scratch directories, and `.mj/keep`, the per-session directory where agents put scratch and evidence. Today Suspend reads every byte of `.mj/keep` several times, compares the files with the list the user agreed to discard in time that grows with the square of the file count, and makes the user wait until the whole clone is deleted.

After this change the time Suspend takes no longer depends on how much disposable data the clone holds. The user sees the top level of `.mj/keep`, newest first, can open subdirectories, and can load further entries 100 at a time. Agreeing to discard the directory is one yes or no. The clone is renamed aside and deleted in the background while the session is already suspended and can be resumed.


## Progress


- [x] (2026-12-24) Measured the costs on a real session and mapped the clone removal path.
- [x] (2026-12-24) Mapped the listing route, consent storage and dialogs; wrote Milestones 2 and 3.
- [x] (2026-12-24) Milestone 1: rename the clone aside and delete it in the background.
- [x] (2026-12-24) Milestone 2: consent covers paths, not contents; `.mj/keep` is one yes or no.
- [x] (2026-12-24) Milestone 3, listing route: newest first, one page at a time.
- [x] (2026-12-24) Milestone 3, dialogs: browsable keep listing in the terminal, web viewer and desktop app.


## Surprises & Discoveries


- Observation: the consent check is a linear search per file. Evidence: 1,500, 3,000 and 6,000 files took 0.68 s, 2.6 s and 10 s in an optimized build.
- Observation: a dashboard suspend sends every shown file back, and the daemon route refuses bodies over 8 MiB, so a session with more than about 32,000 keep files cannot be suspended from the dashboard at all. Evidence: `namedBodyLimit(client.MaxFrameBytes)` in `go/internal/server/server_api_terminal_operations.go`, at about 258 bytes for each file.
- Observation: the session that prompted this work holds 907,000 files (90 GB) in `.mj/keep` and about 7 million entries in the clone. Git is not slow there: `git status` takes 0.1 s because the files are ignored.
- Observation: Suspend deleted untracked files in linked worktrees without listing them, before this work as well. Evidence: on 3cc44f8596 a session with `.claude/worktrees/x/notes.txt` suspended without a question, and after Resume the worktree was back without the file.


## Decision Log


- Decision: delete the clone through a rename and a durable list of trees to delete, instead of extending the deferred cleanup that Podman sessions use. Rationale: that cleanup keeps the session's old path occupied, shows the session as being destroyed, and makes Resume wait, so it would only move the delay. Date/Author: 2026-12-24, Claude.
- Decision: apply the rename at the one place that removes a retired local clone, so Suspend, Destroy, archive and Move all use it. Rationale: one mechanism for one job. Clones on SSH hosts keep the synchronous delete, because a background job there also needs a durable host identity and recovery from lost replies; a follow-up issue records it. Date/Author: 2026-12-24, Claude.
- Decision: a tree that cannot be deleted is reported once and tried again at the next daemon start, not retried in a loop. Rationale: the usual cause, a file another account owns, does not change by itself, and the project's logging rules treat a repeated identical warning as a defect. Date/Author: 2026-12-24, Claude.
- Decision: the rename hands its path to the delete task, instead of waking a task that rereads the table. Rationale: removing an orphaned worker and cleaning up a source kept after a Move also retire clones, and neither is a lifecycle operation, so waking the task from there missed them. Review then found that rereading the table also made one slow tree block the rest, let a failed read strand every tree, and needed a disk check during daemon startup. Handing over the path removes all of these. Date/Author: 2026-12-24, Claude.
- Decision: the background task does not remove empty parent directories. Rationale: creating a clone is "make the parent, then make the child", so anything that removes the parent outside that sequence can make a Resume fail. Nothing owns those directories across sessions and instances, and an empty ignored directory is harmless. The older foreground cleanup of SSH clones and linked worktrees still does this; an issue records it. Date/Author: 2026-12-24, Claude, after review.
- Decision: accept that a tree still being deleted when the store moves to another host with `mj migrate` stays on the old host, and that a tree on a file system that is not mounted at daemon start is forgotten. Rationale: both cost disk space only, never work, and need a rare coincidence. Date/Author: 2026-12-24, Claude.
- Decision: an unreadable entry in the keep directory counts as something to discard, and one that disappears during the scan is skipped. Rationale: with a yes or no for the whole directory, neither is a reason to block a suspend. Both used to. Date/Author: 2026-12-24, Claude.
- Decision: the terminal's suspend and move requests have no size limit; the web action route keeps its 32 MiB prompt limit (#2470). Rationale: the terminal sends back the whole shown list, over a local authenticated route. The web route is reachable from remote browsers, and at about 95 bytes for each path it still has room for more than 300,000 untracked files. Date/Author: 2026-12-24, Claude.
- Decision: run the suspend preflight only with the current worker build; stage it beside an older installed one. Rationale: an older worker reads and hashes every file, and a parked remote session can keep one for a long time. The host stores each worker build once, so staging again costs a link. This also removed the translation of old results. Date/Author: 2026-12-24, Claude.
- Decision: one suspend preflight, `checkpoint.SuspendPreflight`, runs where the files are; the worker and the daemon's local path both call it. The daemon sends a Move's exclusions as typed and never interprets a target's path. Rationale: three review rounds found the daemon reading a target's path by its own system's rules, and the two copies of the loop had both missed linked worktrees (#2478). The preflight and the capture check now take their items from the same function. Date/Author: 2026-12-24, user (chose this over fixing the findings one by one), Claude.
- Decision: the keep scan cannot fail. A missing entry is skipped, anything else that cannot be read counts as present, and a regular file named `.mj` means there is no keep directory. Rationale: the scan only answers whether to ask. Date/Author: 2026-12-24, Claude.
- Decision: page the existing file listing route instead of adding a keep-specific one. Rationale: it already runs on every target type and handles older workers. Date/Author: 2026-12-24, Claude.
- Decision: start with 30 entries and load 100 at a time, with drill-down. Rationale (user): a full list is not useful, but the user must be able to look further. Date/Author: 2026-12-24, user.
- Decision: no hashes, sizes or timestamps in keep consent. Rationale (user): nobody cares whether a file changed after agreeing to discard it. Date/Author: 2026-12-24, user.
- Decision: the same for ordinary untracked files and nested repositories, but Suspend still refuses when a path appears that was never shown. Rationale: a new untracked file can be work the agent forgot to `git add`. Date/Author: 2026-12-24, user.


## Outcomes & Retrospective


Suspend no longer takes longer when a clone holds more disposable files. On a local Linux disk, with 200,000 files in `.mj/keep`, a 1 GB file and a sparse 2 GB file, the suspend dialog had its data in 0.4 s, the session was stopped after 2.1 s, and the background delete finished at 3.9 s. Neither large file was opened. With 700,000 ignored files the session was stopped after 1.8 s, and a Resume was running before the delete finished. In a Podman session that still had an older worker, the preflight took 1.2 s the first time and 0.7 s after that.

The dialogs in the terminal, web viewer and desktop app list the keep directory newest first, 30 entries and then 100 at a time, and open subdirectories in place. The desktop app shares the web dialog, so it needed no code of its own.

Suspend also asks about untracked files in linked worktrees now (#2478). It used to delete them without a question.

What remains: SSH clones are still deleted in the foreground (#2452), a web suspend request is limited to 32 MiB (#2470), a Move exclusion typed in the wrong case is still moved on a file system that ignores case (#2483), and a dry run reports too small a size when part of the keep directory cannot be read (#2494). Nothing here has run on a real Windows or macOS machine outside CI.

Lesson: most review findings came from two causes, the daemon interpreting a path that belongs to another machine and the same check written twice. Moving the check to the machine that holds the files removed both. Starting there would have saved three review rounds.


## Context and Orientation


The daemon (`go/internal/daemon`) runs lifecycle operations through the controller (`go/internal/controller`) and keeps its records in SQLite (`go/internal/store`, migrations in `go/internal/store/database_schema.go`). A managed clone is the checkout Mjolnir creates for a session at `<repository>/.mj/clones/<session-id>`.

Retiring a checkout ends in `removeManagedWorktreeCheckout` in `go/internal/controller/controller_worktree.go`. For a clone it removes a sibling staging directory `<session-id>.move-keep`, removes the clone through `targets.RemoveTreeOnManagedTarget`, and then tells the build cache tool `mbx` to drop its state for the old path. `cleanupManagedWorktree` afterwards removes `.mj/clones` and `.mj` if they are empty. Every caller has already stopped the session's processes. The session record becomes Stopped only after this returns.

Two other callers in the same file use `targets.RemoveTreeOnManagedTarget` to clean up a clone whose construction failed. They must keep the synchronous delete, because they reuse the path at once.


## Plan of Work


### Milestone 1: background deletion


Add a table `pending_tree_removals` with one row for each renamed tree: its absolute path (primary key) and when it was recorded. The migration is compatible: it adds a table that older code never reads. Add store functions to record, list and forget a path.

In `removeManagedWorktreeCheckout`, for a clone on the local machine, replace each synchronous removal with a detach step. The step returns "absent" when the path does not exist, and falls through to the existing removal when the path is not a real directory. Otherwise it chooses a new sibling name, `.removing-<name>-<random>`, in the same directory, records that name in the store, and renames the tree. The record is written before the rename so that a crash cannot leave an unknown tree. If the rename fails, return the error, as a failed delete does now, and leave the record: a network file system can report a rename that took effect as failed, and the next daemon start settles either case. Renaming a directory on Windows fails while a process holds a file in it, so retry there within the bounds the current Windows delete uses. The `mbx` release still runs in the foreground straight after the rename, before a Resume can reuse the path.

The daemon owns the deleting. The rename hands its path to one supervised task through the queue `controller.RetiredTrees`, and the task deletes each tree in its own goroutine, so a slow disk or a very large tree does not hold up the others. After a delete it forgets the record. It touches only the path it was handed: never the original clone path, and never the parent directories, because a Resume can be creating a clone there. An empty `.mj/clones` can therefore stay behind. It holds no upgrade admission and daemon shutdown does not wait for it: a half-deleted tree is still recorded, and the next daemon finishes it. The table is read once, at daemon startup and before any session operation can run, so every row found there belongs to an earlier daemon. Startup only reads the rows; the task looks at the disk, so a stalled network mount cannot delay readiness. A recorded path that does not exist is a finished delete or a rename that never happened, and its record is forgotten. A failed delete is logged once at WARN with the path, shown to the user as a notice, and not tried again until the next start.


### Milestone 2: consent covers paths, not contents


Consent is the record of what the user agreed to lose. It lives in `go/internal/core/suspend_consent.go`: `UntrackedConsent` is none, any, or an explicit list of `UntrackedItem`. It is sent by the clients, stored in `sessions.closing_consent` and inside `session_moves.operation_json`, and checked by `checkOriginDeltaPreflight` in `go/internal/controller/controller_lifecycle.go` (before and after the worker stops) and by `CaptureSessionSnapshot` in `go/internal/checkpoint/snapshot.go`.

Remove file identities. `UntrackedPath` and `UntrackedItem` keep the checkout and path and lose the content hash. Decoders ignore an `identity` key in an older stored record. Remove the hashing functions, the "unreadable file" identities, and the extra "discard all untracked" confirmation in the terminal and web, which existed only because an unreadable file cannot be hashed. A nested repository is one path; do not walk it unless something still displays its size.

Replace the per-file keep items with one item, `KeepDir`, that names only the checkout. A stored or received `KeepDirFile` item from an older build decodes as consent for that checkout's keep directory. Replace the per-item `Covers` search with one operation that takes all current items and returns those not covered, using a lookup table, so the check is linear.

The preflight reports `keep_dirs` in place of the file list: one entry for each immediate child of `.mj/keep` that contains at least one file or link, with the checkout, the absolute path on the target, and a display title. The child named after the session is the session's own directory; the others belong to sub-agents and carry the sub-agent's title. If loose files sit directly in `.mj/keep`, that directory gets an entry too. Finding out whether a directory holds anything stops at the first file. Untracked paths, nested repositories, stashes and unfinished operations come from the main checkout and from every linked worktree in it, and are shown with the worktree's path. A Move leaves out what it carries to the destination. The total size is computed only for a dry run and for paths the user chose to skip in a Move, from file metadata alone.

After the worker stops, Suspend asks the same question again. If the keep directory holds something and no consent covers it, it refuses as it does today. If consent covers it, new or changed files do not matter.

The stored JSON changes shape, so the schema revision is raised and classified breaking, using the metadata-only step that revisions 159 and 184 used. The terminal's suspend and move routes stop limiting the request body, because the list of ordinary untracked paths has no fixed bound and the caller is already authenticated.


### Milestone 3: browse the keep directory


`GET /api/v1/sessions/{id}/files?path=...&list=true` already lists one directory on any kind of target by running `worker fetch` there. Add optional `sort=newest`, `offset` and `limit`, and a `total` in the response. Sorting and slicing happen on the target, so a directory with a million entries sends one page. Without the new parameters the response is unchanged. An older worker rejects the new flags with exit status 2, and the daemon already answers that by staging the current worker binary and retrying. Add a client method for the terminal in `go/internal/client` and for the web in `web/src/api/client.ts`.

Both dialogs show each keep directory from the preflight. The session's own directory opens at once; sub-agent directories start closed. A listing shows directories and files newest first with name, modified date and, for files, size. It starts with 30 entries, and an "... and N more" row loads 100 more each time it is activated. In the terminal the listing is a focusable list inside the suspend dialog: Enter opens a directory or loads more, Left or Backspace goes up, a line shows the current path, and mouse clicks work. In the web viewer it is an expandable tree with its own "N more" row at each level. The desktop app imports the same React component, so it needs no change of its own. Requests run in the background, a late answer for a closed dialog or an older request is dropped, and a failed listing shows the error with a retry but does not block Suspend.


## Concrete Steps


Work from the repository root. Run focused tests with `go/scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`, then `go/scripts/go-dev vet ./internal/<pkg>`, `gofmt -l` on changed files, `golangci-lint run ./...` in `go/`, and `GOOS=darwin go vet` and `GOOS=windows go vet` on the changed packages.


## Validation and Acceptance


Milestone 1: a daemon test blocks the background delete after a suspend. The session is already Stopped with no target and offers Resume. A sentinel file is then placed at the original path, the daemon is replaced, and the next daemon deletes the renamed tree and its record while the sentinel survives. A second case records a path and stops before the rename: the next daemon forgets the record and leaves the original clone alone.

Milestone 2: with consent for the keep directory, adding and changing keep files after the dialog does not stop the suspend. Without it, a keep file created before the worker stops makes Suspend refuse. A changed untracked file does not refuse; a new untracked path does. A stored consent from the previous revision still decodes and covers the same things. Checking 100,000 shown paths takes well under a second.

Milestone 3: in an isolated instance, a session whose keep directory has 250 entries shows the newest 30 and "220 more"; activating that row twice shows all of them, and opening a directory lists its contents, in the terminal and in a browser.


## Idempotence and Recovery


Deleting a recorded tree can be repeated: a tree that is partly or completely gone is success. Test daemons run with their own configuration and data directories.


## Artifacts and Notes


None yet.


## Interfaces and Dependencies


No new dependencies.

Revision note (2026-12-24): specified Milestones 2 and 3 after mapping the listing route, the stored consent forms and the dialogs.
