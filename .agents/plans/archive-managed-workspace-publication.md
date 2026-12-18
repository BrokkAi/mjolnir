# Plan 2 — Check managed workspaces and resolve recurring clone archive blockers


This living ExecPlan follows `.agents/PLANS.md` and builds on `.agents/plans/archive-publication-recheck-starvation.md`. The user approved this revision for implementation.


## Purpose / Big Picture


A managed workspace is a set of repositories MJ cloned on the computer or container where a session ran. When that target is gone, the saved archive or mirror may be the only copy of a user's work. Let the existing hourly archive job remove old stopped workspaces only when every saved repository is clean and its work is available on the remote the user accepted. Keep the conversation searchable and let normal session deletion remove the corresponding mailbox outbox rows.


## Progress


- [x] (2026-12-18 16:02Z) Trace eligibility, saved sources, recovery verification and final deletion after Plan 1.
- [x] (2026-12-18 16:04Z) Check the size and shape of the affected population read-only and draft this proposal.
- [x] (2026-12-18 16:12Z) Incorporate the approved concurrency change and propose a retry interval for unchanged inconclusive results.
- [x] (2026-12-18 16:20Z) Diagnose the 639 unknown results against archive metadata, fresh GitHub refs and recent mirrors. Propose a narrow exception for independently preserved tags.
- [x] (2026-12-18 16:26Z) User approved the expanded plan.
- [x] (2026-12-18 16:29Z) Reproduce the missing assessment and generalize the existing checker.
- [x] (2026-12-18 16:31Z) Connect scheduling, conditional writes, preview and teardown. Prove retention and deletion in isolated tests.
- [x] (2026-12-18 16:35Z) Pass the original focused suites, documentation build, lint and native and cross-platform vet. Resolve independent review findings and submit for final review and validation before push.


## Surprises & Discoveries


On December 18 a read-only check found 3,660 top-level managed workspace owners stopped at least 14 days with an archive. Their sessions accounted for 116,401 targeted outbox rows. Of these, 3,439 owners without children accounted for 31,942 rows. Another 221 owners with children accounted for 84,459. Two multi-repository owners alone accounted for 21,503 rows. These are overlapping populations and upper bounds on possible cleanup. Publication remains unproven.

In a small sample, 15 of 26 saved repositories used HTTPS for the same GitHub repository the session recorded over SSH. Literal URL equality would miss them. A stopped workspace also lacks the permanent source checkout that the current clone checker uses for Git history. MJ already has a local Git clone cache that can sometimes supply this history.

The 639 old unknown clone assessments account for 41,503 outbox rows. A December 18 read-only comparison found 283 evaluation sessions with missing source directories and only 12 outbox rows. Another 25 had unavailable or changed sources, incomplete captures or edits. Of 331 with matching origins and no apparent edits, 312 had a tag or note mismatch with GitHub. For 307 of those, every mismatch matched the source repository by name and exact object ID. All 110 recent stopped MJ clone mirrors checked had the same local-only tag, including one from December 18.

Independent review identified a source-repair race. Upgrade admission alone did not prevent a source repair from saving midway through an archive. The save now waits for the same per-session live sync guard and checks the original inputs against a fresh controller load. Network verification remains outside the guard. The isolated test first saves a valid repair, then verifies that a delayed second repair cannot recreate a deleted session.

In 285 cases with matching source refs, saved branch commits and HEADs could be proved from a subset of advertised tips even though other advertised tips were missing locally. Those sessions accounted for 13,518 rows. This diagnostic read manifests and compared refs. It did not perform full archive verification, history or ownership checks and cannot authorize deletion.


## Decision Log


December 18 decision. Generalize Plan 1's per-repository check and run it for every repository in a workspace. Require all of them to pass. Shared-child eligibility, cache population and direct mailbox cleanup remain separate decisions.

December 18 scheduling decision. The user approved keeping four checks in flight and refilling free slots until the pass has processed its candidate list. The old four-per-pass limit would take about 38 days for 3,660 checks even without competition. Keep the hourly trigger and oldest-first ordering.

December 18 retry decision. An unchanged inconclusive assessment should become eligible after 24 hours. The stored check time already survives daemon restarts, which trigger an immediate archive pass. In the production snapshot, 639 older managed checkouts had unknown results. If all stayed unknown, hourly retries would mean 15,336 repeat checks per day. A daily interval reduces the cost at the expense of detecting a later push or remote recovery up to roughly a day later. A changed recovery copy or accepted workspace source bypasses this delay.

Use only the session's accepted project snapshot to identify workspace destinations. A change to a saved project's settings must never silently redirect a check. Reuse local Git objects when available. Avoid fetching, creating checkouts or starting targets. If evidence is insufficient, retain the session.

December 18 policy decision. The previous contract in `docs/src/content/docs/sessions.md` required every saved ref on the push remote. Allow one explicit archival exception for managed clones when a tag is duplicated exactly in the user's independent source repository. Keep the publication status unknown for these sessions. Keep branches, HEADs, notes and all managed workspace refs subject to the existing remote requirements. Never infer that a tag was inherited from its name or its frequency. No bulk deletion, retroactive published flags or production data edits.


## Outcomes & Retrospective


Before implementation the workspace received no publication assessment and the fifth eligible clone kept its 2000-01-10 check time. In isolated tests the new pass reached all five clones and skipped them on an immediate restart. A clean workspace and a clone with an independently preserved tag archived together. Both conversations remained searchable, and both targeted outbox rows disappeared. Changing an annotated source tag during a queued teardown retained the original session, checkpoint and mailbox row even though the peeled commit stayed the same. The two-repository tests rejected a secondary commit found only on the primary remote.


## Context and Orientation


In `go/internal/core/state.go`, `StateState.CheckoutForRecord` distinguishes an owner from a child borrowing its parent's checkout. `SessionRecord.PublicationStateIn` already treats owned managed clones and managed workspaces alike. In `go/internal/controller/controller_publication.go`, `CloneNeedsPublicationCheck` currently selects only a managed clone with a source checkout. A workspace therefore waits for a verdict the scheduler never requests.

In `go/internal/controller/controller_resume_select.go`, `verifiedRecoveryCopies` verifies the archive and mirror that deletion would remove. A mirror is the session's saved data from live synchronization. This differs from the Git clone cache, a local store of Git objects that supplies history but says nothing about what is published today. `go/internal/controller/controller_resume_origin.go` allows a source repair on a stopped session, so the accepted project can change even while both recovery copies remain unchanged.


## Plan of Work


### Milestone 1. Reproduce the gap and share the evidence readers


In `go/internal/daemon/daemon_archive_publication_test.go`, extend the isolated setup from `TestArchivePublishedCloneRecoveryCopies`. Add `TestArchivePublishedManagedWorkspace` using an old indexed workspace with an accepted project, clean archive, local bare Git server fixture and one targeted mailbox row. Simulate a network remote entirely locally using a test-only SSH command and temporary repositories. Before the change, the workspace receives no dated assessment. Confirm this failure with the daemon command below.

In `go/internal/controller/controller_publication.go`, generalize the single-repository reader to collect evidence keyed by saved repository ID from each verified copy. Use the existing legacy reader and `snapshotEvidence` for OriginDelta archives and sealed mirrors. Keep Plan 1's single-repository checks for clones. For a workspace, require exactly the accepted bundle's repository IDs once per copy, with a consistent primary. Reject incomplete, extra, duplicate, metadata-only, retained-only or plain-directory entries and unsealed or history-only mirrors. Check all copies for edits, stashes, unfinished operations, linked worktrees and submodule changes before contacting remotes. An explicit dirty or stashed copy blocks archival. A verification failure produces a dated unknown result.


### Milestone 2. Prove publication for each repository


For each workspace repository, use `session.Project.NetworkSources[id]` for the accepted fetch URL and push destinations. Require a validated network source and agreement between that source, the recorded origins and every explicit push destination. Use `core.CanonicalGithubHTTPSURL` with shorthand rejected to compare default GitHub SSH and HTTPS spellings for the same owner and repository, ignoring case there. Require exact credential-redacted matches elsewhere. Reject missing or ambiguous sources and unexpected Git URL rewrites. Keep the existing clone source and push checks intact. Do not trust an arbitrary URL from an archive as the destination to contact.

Share one remote reference parser and publication policy. Ask Git for currently advertised branch tips, tags and notes once per distinct accepted remote per session, using the existing bounded executor, unattended Git environment and scoped credential handling in `go/internal/core/remote_git.go`. Keep credentials out of diagnostics and stored results. Compare each repository's saved refs only with its own destination. A tag or note must match by name and object ID. A saved branch commit or HEAD must equal a current branch tip or be a proven ancestor of one.

For ancestry, split the path and target arguments of `verifyPublishedCommits` from the clone descriptor. Retain the clone path for clones. For workspaces use an existing local source path from the accepted repository if available or the local bare repository identified by `buildcache.MirrorRepoRelativePath` in `go/internal/buildcache/git_cache.go`. Use only the commit graph with Plan 1's graft, replacement and lazy-fetch protections. Cached refs, object existence and fetching a commit by ID cannot prove publication. If the available graph cannot prove ancestry, record unknown. No graph is necessary for exact matches.

When a walk is needed, use a single Git object query to select the freshly advertised branch tips available locally as commits. Proving reachability from even one such tip is sufficient. Pass every remaining saved commit to the walk. Never skip a missing saved commit, ignore a failed traversal or treat an empty set of usable tips as success. Test an unavailable unrelated remote tip alongside a fully provable branch, then remove the only usable tip and verify retention.

For the approved tag exception, compare missing or changed tags in one read of the verified local source's tags. Require the exact ref name and full object ID, including the annotated tag object, and a readable object. Verify the repository root and its Git storage are independent of the checkout being removed. Reject other MJ-managed sources, caches, alternate object stores, paths that depend on the session, ambiguous origins and inaccessible sources. Restrict this exception to local managed clones. If two copies require different local objects for one tag, retain both. A matching peeled commit, an unreferenced object or a remote-tracking ref is insufficient.

Keep this evidence separate from the published verdict. Only after every other check passes, record the specific source repository and required tag names and IDs in an optional field of `core.PublicationAssessment`, with state unknown. Check compatibility with existing stored JSON. Use a single archive eligibility helper for preview, selection and teardown. Before removing a clone relying on that evidence, recheck the source identity, independence, origin and exact tags under lifecycle exclusion. If anything changed or a read fails, retain the session and invalidate the conditional evidence. Never present this as remote publication. Update the archive contract in `docs/src/content/docs/sessions.md` and its translations.

Use distinct source and session repositories in the tests. Verify retention when the tag exists only in the session, differs by annotation, moves while queued or belongs to another managed clone. A matching source tag must never excuse an unpushed branch, dirty file or stash. Keep the original remote-only publication assertions. Test the conditional archive decision separately.

In `go/internal/controller/controller_publication_test.go` cover two repositories where only the secondary has unpublished work, a commit present only on the wrong remote, a moved or missing tag, an advanced branch with and without usable history, differing GitHub spellings, a different fork, conflicting push destinations and an unreachable remote. Verify that a clean archive cannot hide a dirty mirror or vice versa. Run the controller command below.


### Milestone 3. Use the same decision through deletion


In `go/internal/core/state.go`, share the checkout-kind predicate in `PublicationStateIn` with scheduling. Match the resolved checkout directly, keeping borrowed children, attached paths and legacy worktrees on their existing paths. Preserve the age cutoff and no-copy exclusion. Use `CurrentPublication()` to skip current published, dirty or stashed results. For other current results, parse `CheckedAt` with `core.ParseChronoRFC3339` against a single pass start time. Under the daily policy, skip a valid attempt less than 24 hours old. Treat missing, malformed or future timestamps as due. New or superseded results are due immediately at the next pass.

In `go/internal/daemon/daemon_resume.go`, have `archiveAgedSessions` build one ordered list of eligible sessions at the start of the pass. Remove the truncation. Consume each entry once, passing the resolved checkout to the generalized checker. Start up to four checks and replace each completed check with the next entry. Save each result conditionally as it arrives. Never requeue an entry within a pass, even if its write loses a race. Stop starting checks on cancellation or upgrade drain and release archive preparation promptly. Keep the existing protection against overlapping archive jobs. Unsupported workspaces with copies receive dated unknown results.

Bind a workspace verdict to the recovery digest and the accepted project snapshot using a domain-separated SHA-256 digest of their deterministic encoding. Keep the current stored field and existing clone digest. Compare the raw recovery digest separately when loading a mirror. Use the workspace-aware digest in `CurrentPublication`, the conditional write in `go/internal/store/database_sessions.go` and the selected-versus-current check in `tearDownStoppedSession`. A repaired source or a replaced copy must invalidate both positive and negative results, even while a check or teardown is queued. Re-resolve ownership under lifecycle and live-sync exclusion before deletion. Require a current clean published result or the approved clone-only tag exception. Use the same eligibility helper in `go/internal/history/archive.go` for selection and preview. Preserve child and history checks, manual destruction and the outbox deletion trigger.

Exercise the source-change race in `go/internal/store/database_session_mirrors_test.go` and queued teardown in `go/internal/daemon/daemon_resume_test.go`. Verify preview and actual selection agree in `go/internal/history/archive_test.go`. Run the daemon regression again. The clean workspace and targeted row should disappear with its conversation still searchable. Its dirty, unverifiable, resumed, unindexed or still-dependent counterparts must retain their rows. Include a mixed clone and workspace batch and verify that a borrower cannot consume a slot.

Update `TestArchiveRechecksMakeProgressPastCheckpointlessClones` so all five eligible sessions advance exactly once in one pass and none repeat on an immediate second pass after reloading the store. Test the retry boundary with a fixed time, including a changed source during the interval. Use controlled completions to prove a fifth job can start while the first is still blocked, concurrency stays at four or fewer, and drain stops refilling. Avoid sleeps.


## Concrete Steps


From the repository root, run focused checks with isolated test stores and temporary Git repositories. Start with the new daemon test by exact name before changing the checker. Repeat after integration.

    go/scripts/go-dev test ./internal/daemon -run '^TestArchivePublishedManagedWorkspace$' -count=1 -v
    go/scripts/go-dev test ./internal/controller -run 'Test.*Publication|TestStoppedOriginDelta|TestMultiRepoLiveMirrorRestore' -count=1 -v
    go/scripts/go-dev test ./internal/store -run 'Test.*Publication|TestSessionMirror' -count=1 -v
    go/scripts/go-dev test ./internal/history -run 'Test.*Archiv|TestAged' -count=1 -v
    go/scripts/go-dev test ./internal/daemon -run 'TestArchiv|TestDeferredCleanup.*Archive' -count=1 -v
    go/scripts/go-dev vet ./internal/core ./internal/store ./internal/history ./internal/controller ./internal/daemon
    git diff --check

Check formatting on changed Go files. Commit only this work after focused validation, request independent review and run the remaining checks from `go/` on the proposed commit.

    golangci-lint run ./...
    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...

Resolve findings and repeat review and affected checks before pushing to `origin/master`.


## Validation and Acceptance


Confirm the named tests actually run and each package reports `ok`. Exercise legacy archives, OriginDelta archives, sealed mirrors and coexisting copies. A single repository with unproved work must prevent deletion of the whole workspace. An inconclusive attempt must give the next session a turn. Existing Plan 1 clone tests must pass unchanged in behavior.


## Idempotence and Recovery


Each test gets fresh temporary state. No schema change, backfill, production cleanup or live installation is required. A later pass retries inconclusive checks when due. Discard a result if its inputs changed during verification. Never delete a recovery copy to make a test or retry succeed.


## Artifacts and Notes


The December 18 counts describe a read-only snapshot. No production cleanup estimate assumes that these sessions are all clean or have complete Git history. During implementation record the first failing assertion and the successful archive and retention results here.


## Interfaces and Dependencies


Generalize the existing functions into `NeedsPublicationCheck(session *core.SessionRecord, checkout core.Checkout, now time.Time) bool` and `AssessPublication(session *core.SessionRecord, checkout core.Checkout, config *core.Config) (core.PublicationAssessment, error)` in the controller. Keep one aggregate verdict per session, one conditional store write, one scheduler and the existing Git executor. No new services or persistent caches.

December 18 draft extends the verified-copy checker to managed workspace owners and leaves borrowed-child lifecycle decisions for separate review.

December 18 revision separates concurrency from total throughput and proposes a daily retry interval to bound repeated work across passes and restarts.

December 18 investigation extends the proposal to recurring source tags and incomplete local Git graphs. Originless sessions can still be created today. Leave the evaluation records intact unless separately confirmed disposable. For unique work, preserve it until it is published or the user explicitly chooses to discard it. Never use a benchmark name, age, an indexed conversation or an unchanged HEAD alone as proof.

December 18 implementation revision records approval and the isolated test outcomes. A conditional proof remains unknown for display and carries the exact source tag requirements for a final independent read.

December 18 review revision serializes origin repair with archive teardown in `go/internal/daemon/daemon_terminal_repositories.go`. Use `core.ParseGithubRemote` to distinguish SSH and HTTPS from HTTP when comparing different URLs. Keep nested annotated tags when the remote does not match because Git can peel through intermediate objects whose storage we have not checked.
