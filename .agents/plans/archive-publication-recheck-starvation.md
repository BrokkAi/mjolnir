# Plan 1 — Give stopped clones one publication check and restore progress


This living plan follows `.agents/PLANS.md`. Keep progress, discoveries, decisions and outcomes current. The user approved this revision for implementation and push.


## Purpose / Big Picture


MJ periodically removes old stopped sessions after preserving their conversations. Before removing a managed clone, MJ must prove that the saved Git work is available outside the session. This is the publication check. The job can currently waste every check on clones without an archive file. Some have a newer kind of recovery copy that Resume already understands.

After this change, an old clone can be checked whether its work is in an older archive, an OriginDelta archive (a snapshot relative to a Git remote), or a sealed mirror (the final saved copy from live synchronization). A failed check leaves the work intact and lets other sessions get a turn. An isolated archive pass will demonstrate both progress and safe retention.


## Progress


- [x] (2026-12-18 15:34Z) Trace the four-slot scheduling failure.
- [x] (2026-12-18 15:43Z) Trace Resume, mirror metadata, the publication result and its consumers. Incorporate the checker rewrite into this plan.
- [x] (2026-12-18 15:46Z) User approved this revision.
- [x] (2026-12-18 15:48Z) Reproduce starvation and establish the safety cases in isolated tests.
- [x] (2026-12-18 15:50Z) Implement the common checker and bind results to current recovery data.
- [x] (2026-12-18 15:52Z) Integrate scheduling, preview and final teardown and run focused regressions.
- [x] (2026-12-18 15:55Z) Pass lint, native vet, Darwin and Windows vet and complete independent review of the first commit.
- [x] (2026-12-18 15:56Z) Reproduce and fix both review findings. Submit the fixes for final review and repeat validation before pushing this item only.


## Surprises & Discoveries


Production had five old managed clones without a checkpoint archive. Four had sealed mirrors with Git metadata and one had neither source. The scheduler placed all five ahead of previously checked clones. The checker rejected all five without updating their check times. Of 962 old clones with archives, 289 had the explicit reason `new-format publication assessment is not implemented yet`. The remaining 673 still need the old archive reader.

Resume already verifies and selects the best recovery copy. A verified copy can still contain unpublished work. A local mirror being called “published” in the store only means it is available for Resume. It says nothing about Git publication.

Git follows legacy grafts in `.git/info/grafts` even with replacement objects disabled. Also, `git config --get remote.origin.url` returns the last URL while `ls-remote origin` contacts the first. Both cases produced a false published result in local tests. The history walk now disables grafts on the host running Git and the remote check requires one matching effective URL.


## Decision Log


On December 18, the user requested one change covering scheduling and the checker. The earlier proposal for a new archive-only API is withdrawn. Use Resume's selection, two small evidence readers and one Git policy. OriginDelta archives and mirrors already share `core.WorkspaceSnapshotMetadata`. No plugin interface, persistent queue, temporary archive conversion or new background service is needed.

Keep the existing age threshold, four parallel checks and hourly schedule. Limit this item to independent managed clones. Managed workspaces and shared subagent ownership have separate eligibility questions and will each get their own review. Existing safeguards on other checkout types stay in place.


## Outcomes & Retrospective


The isolated regression first failed on the first eligible clone, whose check time stayed at 2000-01-06T00:00:00Z. With the fix, the four oldest eligible clones advanced on the first pass and the fifth on the next. TestArchivePublishedCloneRecoveryCopies archived the legacy, OriginDelta and sealed mirror clones in one pass, retained their history and removed their outbox rows. A damaged clone and its outbox row survived with a dated unknown assessment. The controller, daemon, store and history regression tests passed. A session with no recovery source stays out of this queue and remains protected. Missing data alone cannot establish that discarding a checkout is safe.


## Context and Orientation


In `go/internal/daemon/daemon_resume.go`, `RuntimeState.archiveAgedSessions` picks the batch, runs checks, saves results and asks `go/internal/history/archive.go` which sessions may be removed. `tearDownStoppedSession` later obtains exclusive lifecycle access and pauses live synchronization. The record may have changed while waiting.

In `go/internal/controller/controller_publication.go`, the current checker reads only the older Git fields. In `go/internal/controller/controller_resume_select.go`, `selectRestoreSourceOf` verifies available sources, prefers complete copies and chooses the newest among equivalent ones. Its public-to-package entry point is `selectRestoreSource` in `go/internal/controller/controller_resume.go`. The store currently ties each verdict to an archive's SHA-256 digest, a fingerprint of its contents. Mirror replacement must invalidate a verdict just as archive replacement does.


## Plan of Work


### Milestone 1. Reproduce the failure and preserve existing behavior


In `go/internal/daemon/daemon_resume_test.go`, use the isolated store and real archive pass setup from `TestArchivingOldChildrenNeedsNoIndexCopyAndPreservesTheParent`. Add `TestArchiveRechecksMakeProgressPastCheckpointlessClones` with the comment `// Hard-won: d3f6b0579b: checkpointless clones monopolized archive rechecks`. Put five clones with neither source ahead of five with distinct old check times and verifiable archives whose remote status remains unknown. Use temporary repositories and the existing checkpoint helpers. On the original code no timestamp advances. After the change the oldest four advance on pass one and the fifth gets a turn on pass two. No queue state or sleeps are needed.

Use the existing real Git fixtures in `go/internal/controller/controller_publication_test.go` and mirror fixtures in `go/internal/controller/controller_resume_tests_select_test.go`. Preserve the staged-edit regression while changing its expected reason from unsupported format to actual unpublished work. Record baseline results before editing production code.


### Milestone 2. Replace the archive-only checker


Replace `RefreshStoppedClonePublicationForWorktree` with a controller operation that takes the stopped session, its resolved owned clone and controller configuration. Extract the existing collection and verification of recovery candidates from `selectRestoreSourceOf` into one private function in `controller_resume_select.go`. Resume keeps its existing ranking and fallback behavior over those candidates. The checker calls the same function once in full restore scope. It needs no ranking logic.

In `go/internal/controller/controller_lifecycle.go`, `destroyStoppedSessionSteps` removes both the archive and the mirror. Require proof for every copy that would be deleted. Reuse verified manifests and query each distinct remote once per assessment. If any recorded copy fails verification, lacks repository coverage or is an unsealed or history-only mirror, record unknown with a reason. Keep both copies if either contains local work. Add a regression where Resume can use a clean copy but the other contains a stash, and another where one copy fails verification. Neither may authorize automatic archival.

Keep format handling confined to reading evidence. For an older archive, keep the existing checks for patches, untracked files, unfinished Git operations, linked worktrees, stashes, saved refs and push destinations. For OriginDelta read `RepositoryMetadata.OriginDelta`. For mirrors reuse the verified Git-part lookup and published-file reader used by Resume to decode `metadata.json`. Both newer paths then read the same snapshot type. Where the primary checkout or a linked worktree has local edits, saved working state, stashes, changed submodule pins or incomplete capture, retain it. Require complete evidence for submodules and linked checkouts. Missing evidence yields unknown. Never infer cleanliness from empty legacy fields.

Feed those facts to one policy in `controller_publication.go`. A concrete private Go struct is enough. Confirm the configured remote still matches the saved origin and retain the old push-destination checks where recorded. Use MJ's existing bounded Git executor and credentials handling. Require exact name and object matches for tags and notes. For branch work and saved HEADs, accept a match to a freshly advertised remote head or proven ancestry from a saved commit to that head. Use read-only Git ancestry checks against those exact object IDs in the source repository, with replacement objects disabled. If the graph is unavailable or incomplete, leave the result unknown. Do not fetch into or modify a user's checkout. Preserve any stricter legacy safeguards. Report published only when every required fact is proved. Explicit local work is unpublished. Unsupported or unverifiable evidence is unknown. Both retain the session.

Verify with local bare remotes. The same clean pushed work should pass from each format. A staged edit at a pushed HEAD, stash, unpublished commit, missing tag, changed submodule or unverified origin must prevent cleanup. Include the case where a remote branch advanced after the saved commit. Archive and mirror fixtures must exercise the same decision function.


### Milestone 3. Schedule checks and consume only current results


Give the controller one cheap eligibility rule over the loaded record and its resolved checkout. In `archiveAgedSessions`, apply age and this rule before sorting and taking four entries. Use `SessionRecord.HasRecoveryCopy()` and the existing stopped, owned-clone restrictions. Skip genuinely absent sources. Skip conclusive results only while they still describe the current recovery data. Treat stale results as unchecked. Keep never-checked first, then oldest check time. Defer archive reads, mirror verification and remote access until after selection. Every attempted check, including unreadable or unsupported input, returns a dated assessment. Remove the optional “nothing checked” result. A real storage error must still surface.

In `go/internal/core/state.go` and `go/internal/store/database_state_io.go`, make the recovery identity available alongside the existing mirror time without loading large manifests in the age scan. Use the archive digest when there is only an archive. When a mirror exists, fingerprint its immutable generation and build directory, seal state and any coexisting archive digest together. Use one canonical encoding and a distinct prefix for the hash input. Keep the existing stored `checkpoint_sha256` JSON field as a digest and give it a source-neutral Go name. An old archive-only result cannot match a mirror. No new table, migration or backfill is planned.

In `go/internal/store/database_sessions.go`, extend `SetPublicationAssessmentIfCurrent` to compare the expected recovery identity in the same writer transaction as the update. Require a still-stopped session and unchanged inputs. Discard a raced result. Use the same identity comparison for scheduling, `PublicationStateIn`, archive preview and selection in `go/internal/history/archive.go`. Only a current clean published verdict can authorize removal of a managed clone. Keep existing history, ownership and child protections. In `tearDownStoppedSession`, recheck the stopped record, cutoff and publication proof after acquiring lifecycle and live-sync exclusion, before any cleanup. Skip if the record changed. Keep manual destruction separate.

Exercise a replacement mirror, a changed archive, a concurrent resume, and a stale queued teardown using isolated store and daemon tests. A changed source must invalidate both positive and negative cached verdicts. A session that is still safe and indexed should archive through the usual path and its targeted outbox rows should disappear through the existing trigger.


## Concrete Steps


Run these commands from the repository root. Run the starvation regression before and after implementation. Use the existing isolated data directories and temporary local Git remotes. Include the new cases under the indicated test name prefixes and check verbose output for actual execution.

    go/scripts/go-dev test ./internal/daemon -run '^TestArchiveRechecksMakeProgressPastCheckpointlessClones$' -count=1 -v
    go/scripts/go-dev test ./internal/controller -run 'Test.*Publication|TestStoppedOriginDelta|TestMultiRepoLiveMirrorRestoreSelectsNewestCompleteSource' -count=1 -v
    go/scripts/go-dev test ./internal/store -run 'Test.*Publication|TestSessionMirror|TestLifecycleGeneration' -count=1 -v
    go/scripts/go-dev test ./internal/history -run 'Test.*Archiv|TestAged' -count=1 -v
    go/scripts/go-dev test ./internal/daemon -run 'TestArchiv|TestDeferredCleanup.*Archive' -count=1 -v
    go/scripts/go-dev vet ./internal/core ./internal/store ./internal/history ./internal/controller ./internal/daemon
    git diff --check

Check formatting with `gofmt -l` on changed Go files. Commit only this item after focused checks pass. Request independent review while running the remaining checks from `go/`. Resolve findings and review again before pushing.

    golangci-lint run ./...
    GOOS=darwin go vet ./...
    GOOS=windows go vet ./...


## Validation and Acceptance


The two-pass regression must prove forward progress. Verify a mixed batch including a mirror-only clone and a corrupt copy. The mirror gets an actual Git decision and the corrupt copy gets a dated unknown result. Check that preview and execution agree, a concurrent replacement prevents deletion, and clean, indexed clones can archive from all three formats. Confirm that the legacy staged-edit and destination safeguards still pass. Only use isolated stores. Production cleanup is outside this plan.


## Idempotence and Recovery


Each test starts with fresh data. Repeated checks replace the same cached result only while the recovery identity matches. Older archive-only results remain readable. Test the persisted representation against existing rows and confirm an older archive-only reader cannot treat a mirror verdict as proof for an archive. There is no live installation in this plan. Stop after this item for the next user review.


## Artifacts and Notes


The December 18 production snapshot included four sealed mirror-only clones, one clone without either source and 639 archive-backed clones with unknown publication status. These counts describe the incident and are not acceptance thresholds.


## Interfaces and Dependencies


Keep the existing `core.PublicationAssessment` result and Resume's verified selection types. The controller owns eligibility and assessment. The daemon owns the batch size and timing. The store owns the conditional write. Use the existing Go packages and Git executor. Do not introduce an interface hierarchy for the two readers.

December 18 revision replaces the scheduler-only proposal at the user's request. It includes a shared checker and safe use of mirror results in the same item so no interim checkpoint-only API is needed.

December 18 implementation revision records the isolated results. Resume narrows mirror files only after selection so publication sees every verified repository. One read-only Git history walk compares saved commits with the advertised branch tips, avoiding a process per pair of commits.

December 18 review revision records the two Git regressions and their fixes. Both tests now retain the private commit with an unknown verdict. Archive preview continues to estimate bytes for archive files and attachments only. Mirror storage accounting is outside this eligibility change.
