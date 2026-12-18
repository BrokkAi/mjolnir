# Plan 3 — Archive permanently closed children that share a checkout


This living ExecPlan follows `.agents/PLANS.md` and builds on `.agents/plans/archive-publication-recheck-starvation.md` and `.agents/plans/archive-managed-workspace-publication.md`. The user approved the revised plan including a one-time backup and cleanup for old Git archives.


## Purpose / Big Picture


MJ can keep thousands of closed subagent sessions and their mailbox rows indefinitely because the parent owns the checkout. Let the normal archive job remove an old, permanently closed child when it has no independent Git work to lose. Handle the 300 old child ZIPs separately with a verified 30-day backup and one-time teardown. Preserve the parent's checkout, conversation and independent archive requirements. Demonstrate this in an isolated database by archiving a child while its parent runs, then by archiving an eligible stopped family in child-first order.


## Progress


- [x] (2026-12-18 16:46Z) Trace preview, archive selection, publication checks and teardown.
- [x] (2026-12-18 16:50Z) Inspect production counts and saved manifests read-only. Draft the proposal.
- [x] (2026-12-18 17:00Z) Compare old archives with parent checkpoints and separate one-time cleanup from ongoing archival.
- [x] (2026-12-18 17:01Z) User approved the revised plan.
- [x] (2026-12-18 17:03Z) Reproduce blocked archival and deletion after a child became resumable during the wait.
- [x] (2026-12-18 17:05Z) Verify repository-free mirrors and share eligibility between preview and execution.
- [x] (2026-12-18 17:10Z) Test deletion, races, retention and repeated passes. Resolve the independent review finding and pass re-review and validation.
- [x] (2026-12-18 17:05Z) Copy all 300 archives and verify both checksums and contents independently.
- [x] (2026-12-18 17:11Z) User authorized a graceful production restart for exclusive access.
- [x] (2026-12-18 17:13Z) Rehearse teardown and expiry on isolated data and verify the backups with the installed revision.
- [x] (2026-12-18 17:16Z) Retire all 300 matching children, restart production on the same build and verify the remaining records and backup contents.
- [x] (2026-12-18 17:16Z) Schedule the one-time 30-day backup expiry for January 17, 2027 at 17:17 UTC. The timer is active and enabled.


## Surprises & Discoveries


The December 18 snapshot used a 14-day cutoff at 16:46:19 UTC. All 6,184 aged stopped borrowers were permanently closed direct children of their environment owner, with no children of their own. The parent may still be running. These children account for 19,561 targeted mailbox outbox rows.

    Child recovery data                     Children     Targeted rows
    No archive or mirror                       5,874            15,562
    Borrowed mirror only                          10                52
    Older ZIP archive with Git bundles           300             3,947

All ten mirrors were unsealed. Their manifests identify a borrowed checkout, list no covered repositories or retained checkouts and contain no Git file entries. Of the 300 archives, 191 showed at least one indicator such as a patch, untracked files, a stash, a Git operation or a linked worktree. Even a clean-looking archive can contain unique commits. The inspection did not verify file contents or publication.

The 300 ZIPs total 6,823,087,371 bytes (6.35 GiB). They date from September 25 through November 20, 2026. Each has a newer parent checkpoint. In 110 cases the recorded HEAD commits differ. In 67 cases the child has a nonempty staged patch, unstaged patch or untracked file archive whose checksum differs from the parent's. These groups overlap. A difference could be intermediate work. It does not establish whether the work survives elsewhere.

In `go/internal/worker/worker_runtime_unix_live_sync.go`, live sync records `GitCaptureBorrowed` for shared repositories and skips Git capture. No newer borrower ZIPs appeared in the database, including outside the 14-day sample. Treat these old archives as a finite cleanup. The recurring rule will conservatively keep any future borrower ZIP.

Of 221 old managed workspace parents with archives and children, 148 had only children without recovery copies. These parents account for 27,221 additional targeted rows. The other 73 had children with bundles and account for another 57,238. These are potential savings. Each parent must independently qualify.


## Decision Log


Use the existing archive pass and normal session deletion. The missing case follows from current checkout ownership rules and can recur. A one-off purge would leave that bug in place. Introduce no database migration, new job, mailbox sweep or special age threshold.

Decide ownership before following the checkout to its owner. A managed workspace has no raw directory path, so the existing path shortcut misses its borrowers. A parent with a path can let a borrower bypass checks on its own archive. Replace both outcomes with one rule based on the child's lifecycle and saved data.

A seal records that a mirror generation was finalized during a lifecycle transition. For a permanently closed borrower with only a verified repository-free mirror, there is no independent checkout or saved Git payload to protect. Allow that case even without a seal. Keep all existing seal requirements for Git data. Never use this exception to certify a parent's work as published.

Keep every borrower ZIP out of automatic archival, even with a published parent or an old publication result. Leave the publication checker, scheduling and retry policy unchanged. The user chose a one-time cleanup with 30 days to recover historical work. Copy the archives before teardown because MJ reads them while retaining history and removes them during normal deletion. Keep the backup outside MJ's managed directories.


## Outcomes & Retrospective


The isolated daemon regression initially archived zero children. After the fix one closed child is removed, leaving the running owner and suspended sibling intact. A borrower marked resumable during the sync wait and its parent survive. The backup passed all 300 checks with MJ’s streaming verifier. A recovery sample yielded a 4,150-byte patch and 46 Git bundle references. The one-time operation used exclusive controller ownership and the installed revision's stopped-session teardown. It retired 300 children with 3,947 targeted outbox rows. Post-restart verification found zero remaining child records, relationships, checkpoints or targeted rows for that cohort. All 74 owners remained present. The one-time timer will skip modified or held files. The recurring archive change is pushed and awaits deployment.


## Context and Orientation


An environment is the place a session runs. A borrower shares its owner's checkout. An independent subagent owns its own environment. In `go/internal/core/state.go`, `StateState.CheckoutForRecord` resolves ownership and returns `CheckoutBorrowed` for a borrower. Calling `Effective()` follows the borrower to the parent's checkout and loses this distinction.

In `go/internal/history/archive.go`, `SessionsReadyToArchiveFromState` checks stopped age and checkout eligibility. `ArchiveProtectsOwnedSessions` checks durable relationships. `SelectSessionsToArchiveFromState` also requires an indexed conversation for top-level sessions. MJ already excludes subagents from this history requirement. Both the space preview and background archive job use this selection.

In `go/internal/daemon/daemon_resume.go`, `archiveAgedSessions` refreshes publication evidence and selects sessions. `tearDownStoppedSession` reloads under guards that exclude concurrent lifecycle and live sync changes. In `go/internal/controller/controller_lifecycle.go`, `destroyStoppedSessionSteps` uses the borrower shutdown path and deletes the child record. The existing database trigger removes outbox rows targeted at that record.


## Plan of Work


### Milestone 1 — Recognize closed borrowers consistently


Add a regression beside `TestArchivingOldChildrenNeedsNoIndexCopyAndPreservesTheParent` in `go/internal/daemon/daemon_resume_test.go`. Use a running managed workspace parent, an aged stopped child with no checkpoint or mirror, a real environment binding and a permanent close. Before the fix, expect zero archived instead of one. Run the daemon test below to prove the failure.

In `go/internal/core/subagent.go`, project the existing durable `ResumeWithParent` flag into in-memory subagent metadata without changing serialized formats. Confirm the load path in `go/internal/store/database_state_io.go`. Share one predicate over the resolved borrower, registered relationship, close kind and suspension flags. Require a known parent sharing the same environment owner. Preserve `RecoverySubagentCloseKind` semantics for legacy missing close kinds. Reject explicit suspension, automatic suspension, resume with parent, missing or contradictory ownership, and an independent child checkout. Leave independent subagents on their existing path.

In `go/internal/history/archive.go`, handle borrowers before the existing path and worktree shortcuts. Keep the usual stopped age threshold. A qualifying child with no recovery copy needs no Git query or publication record. Avoid scanning every relationship for each newly eligible leaf by grouping direct children once per selection. Keep the existing deepest-first order. In `go/internal/history/archive_test.go`, give borrowed fixtures real owners and relationships. Run the core and history tests below to show equivalent decisions for parents with and without a directory path.


### Milestone 2 — Verify repository-free mirrors


For a mirror-only borrower, use `store.LoadPublishedGeneration` and the existing mirror verification in `go/internal/checkpoint` in the shared durable eligibility check. Match the selected generation and build directory. Require a verified `GitCaptureBorrowed` manifest with no covered repositories, retained checkouts or Git files. An unreadable or inconsistent mirror keeps the session. Do not infer safety from a history-only flag. Keep mirror verification out of the scan over all sessions. Add positive and negative tests for the ten-mirror shape, including a changed generation.

Reject borrowers with a checkpoint before any inherited raw-path or worktree shortcuts. Also reject a mixed ZIP and mirror, any mirror with Git data and any unresolved recovery identity. Test these cases with a published parent and a path-backed parent. Run the history and daemon suites below. Confirm no borrower enters the publication queue.


### Milestone 3 — Remove children safely and let parents qualify normally


In `tearDownStoppedSession`, rerun the same borrower decision with fresh ownership, relationship, close flags and recovery identity under the existing guards. Skip a stale selection. Keep the final durable child check for every parent. A retained, resumed, rebound or unsuccessfully deleted child must keep the parent. Preserve the existing handling of independent children. Exercise the borrower cleanup path with a target present and ensure only that child's workers and data are retired. Keep owner checkout cleanup and recovery checks scoped to the owner.

Extend the isolated daemon tests to cover an active parent, a stopped eligible parent, a protected sibling and a child whose state changes after selection. Assert exactly which sessions and targeted outbox rows survive, confirm the parent's checkout stays intact, and query its retained history after parent archival. Run the daemon suite twice on fresh fixtures. Within each fixture repeat the pass and expect zero additional deletions after eligible work drains. Check that space preview predicts the same decisions for unchanged inputs. Document the borrower rule alongside archival in `docs/src/content/docs/sessions.md`.


### Milestone 4 — Back up and retire the 300 legacy children once


Keep this operation separate from the shipped code. Rehearse with a temporary database containing two closed borrowers, a newer parent checkpoint, an unrelated child and a deliberately changed archive. Use the fixed cohort definition below. Do not expand it to newly aged sessions. Record a private inventory of child and owner IDs, relative archive names, timestamps, SHA-256 checksums and targeted outbox counts. Check that each child is still permanently closed, directly bound to that owner, free of descendants and pending moves, and has the same sole ZIP, no mirror and a newer parent checkpoint. Inventory all managed ZIPs for each child with `store.ParseManagedCheckpointArchiveName` because teardown removes them all. Skip exceptions.

Create a private dated directory under `~/mj-archive-backups/` with owner-only access. Check capacity, copy the ZIPs as independent files and keep the originals in place. Re-read every backup, compare its SHA-256 with the source and database, verify the archive contents and session identity using the existing archive verifier, and demonstrate recovery by reading a saved patch and inspecting a Git bundle in a temporary repository. Finish verification before removing any child. Leave mismatched or missing data untouched and report it.

Use a one-time maintenance invocation of the existing stopped-session controller teardown under exclusive access to the affected sessions. Recheck the inventory and borrower conditions immediately before each teardown. In `go/internal/controller/controller_lifecycle.go`, use `DestroySessionControlledWithCheckoutAndLoss` with branch retention, checkout retention when dirty and no assumed target loss. Use the normal MJ writer and borrower cleanup. Do not run another writer against a live daemon. The generic dashboard destroy action routes through force destroy, so exclude it. If exclusive access would require a live service interruption outside the authorized work, leave the backups in place and report the pending step. Ship no bypass, special date rule or administrative command.

Record completed and skipped entries in the private inventory. Check the removed children and targeted outbox counts against it. Confirm the operation removed no parent or sibling, and verify the backup again. Set a one-time expiry for 30 days after successful cleanup. At expiry delete only the inventoried, unchanged backup files for successfully retired children. Leave failed, disputed or restored entries for review. The backup protects the ZIP contents, including saved Git work, for a limited time. It does not restore mailbox state or the live session.


## Concrete Steps


After approval, work from `~/Projects/mjolnir`. Use the repository wrapper and isolated test data. Start with the new regression, then run the relevant suites at each milestone.

    go/scripts/go-dev test ./internal/daemon -run '^TestArchiveClosedBorrowerOfRunningWorkspace$' -count=1 -v
    go/scripts/go-dev test ./internal/core -run 'Test.*Subagent|Test.*Borrowed|Test.*Publication' -count=1 -v
    go/scripts/go-dev test ./internal/history -run 'Test.*Archiv|Test.*Borrowed|TestAged|TestPreview' -count=1 -v
    go/scripts/go-dev test ./internal/controller -run 'Test.*Publication|Test.*Borrowed|Test.*Archive' -count=1 -v
    go/scripts/go-dev test ./internal/store -run 'Test.*Publication|TestSessionMirror|Test.*Subagent' -count=1 -v
    go/scripts/go-dev test ./internal/daemon -run 'TestArchiv|TestDeferredCleanup.*Archive' -count=2 -v
    go/scripts/go-dev vet ./internal/core ./internal/store ./internal/history ./internal/controller ./internal/daemon
    git diff --check

Verify formatting and inspect the scoped diff. Before pushing an approved implementation, follow repository review rules and run the remaining checks from `go/`.

    golangci-lint run ./...
    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...


For the one-time operation use the production database in read-only mode for inventory. Run the following selection on the December 18 snapshot or reproduce its fingerprint on the live database before copying. The cutoff is fixed to exclude later arrivals.

    SELECT s.session_id, e.owner_session_id, hex(c.sha256), c.created_at
    FROM sessions s
    JOIN environment_bindings b ON b.session_id = s.session_id
    JOIN environments e ON e.environment_id = b.environment_id
    JOIN session_checkpoints c ON c.session_id = s.session_id
    WHERE s.state = 'stopped' AND s.session_id <> e.owner_session_id
      AND julianday(s.updated_at) <= julianday('2026-12-18T16:46:19Z', '-14 day')
    ORDER BY s.session_id;

For the ordered result `rows`, Python's `hashlib.sha256(json.dumps(rows, separators=(',', ':')).encode()).hexdigest()` yielded `6a4bf755bb8f7a79bc778962f97c86effcc5146706b10754562dd3148245d43a` over 300 rows. Each child had exactly one managed ZIP. If the initial fingerprint differs, reconcile against the original inventory before acting. Once frozen, use that inventory on retries. For file verification compare the actual stored SHA-256 text with the computed digest. The SQL hex encoding above is only for reproducing the cohort fingerprint.


## Validation and Acceptance


Confirm the named tests run and each package reports `ok`. The running-parent regression must change from zero to one child archived, leaving the owner and unrelated rows intact. A stopped family can drain in one pass when every member qualifies. The top-level history gate still applies. Exercise a suspended child, a missing binding, a changed close flag, a corrupt mirror and a borrower ZIP with or without publication evidence. Each must survive with its parent. Confirm no borrower publication checks. In the cleanup rehearsal, corrupt a backup and verify deletion is blocked. After a successful run, read the Git payload from the backup and repeat cleanup to prove it cannot remove unrelated sessions. Test expiry against an isolated clock and an unlisted file.


## Idempotence and Recovery


Use temporary databases and local repositories for development and rehearsal. Normal deletion remains child-first. If a pass fails between child and parent, the next pass reloads surviving rows and reapplies all checks. Preserve the existing deferred cleanup failure handling. Never remove a copy to force a retry to pass. For the one-time operation, keep verified copies and the inventory through partial failure. Skip completed entries. Recover work from a copy in an isolated directory before expiry. No direct database edits, production installation or ongoing backup service are required.


## Artifacts and Notes


The initial counts are from read-only database and manifest inspection. The managed workspace regression reported zero children archived where one was expected. Review identified a stale owner recovery refusal that made preview predict zero despite one child being archived. The regression reproduced this, then passed with the owner-only filter. The old missing-repository test now verifies that a child ZIP stays protected even after restoring the owner's branch.

The focused core, store, history, controller and daemon suites passed, including two daemon passes. The native package vet checks, macOS and Windows module vet checks, docs build and link check passed. Lint on the working tree found one formatting issue in an unrelated untracked local test. Lint on an export of the committed Go tree reported zero issues. Independent re-review cleared the change. The reviewed implementation reached master in ca9d745774.

The rehearsal used an isolated database with two eligible children, one altered archive, and an unrelated sibling. A corrupt backup stopped cleanup. Successful teardown then removed exactly two children and their targeted outbox rows while preserving the parent and both protected children. A second pass removed zero. A simulated 30-day expiry skipped changed, held and unlisted files.


## Interfaces and Dependencies


Use a shared state predicate for permanent borrower closure in `go/internal/core`, a single durable borrower check shared through history selection and daemon teardown, and the existing controller teardown for the one-time operation. Reuse the stored relationship flags and recovery identity. No new persistent MJ state, public API or external dependency is needed.

December 18 implementation revision records the preview correction, re-review, and isolated rehearsal.

December 18 revision removes the proposed borrower publication checker extension. The current worker skips borrowed Git capture, and the user chose a verified 30-day backup for the historical cohort.

December 18 maintenance revision records the verified cohort totals and scheduled expiry. No legacy cleanup utility ships with MJ.
